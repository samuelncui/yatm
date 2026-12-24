package restore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func finishRestoreCopy(t *testing.T, runner *jobRestoreRunner, copy *copyCandidate, content []byte) error {
	t.Helper()
	target := runner.restoreTarget(copy.TargetPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0755))
	require.NoError(t, os.WriteFile(target, content, 0600))
	hash := sha256.Sum256(content)
	session := &testReadSession{root: "/mounted"}
	resolved, err := session.Source(mediapkg.ReadRequest{Path: copy.MediaPath})
	source := resolved.Path
	require.NoError(t, err)
	err = completeTestCopy(t, runner, copy, source, target, hash[:], content)
	if err != nil {
		return err
	}
	if _, err := session.Finalize(context.Background(), nil); err != nil {
		return err
	}
	return runner.finalizeOutputs(context.Background(), copy.MediaID)
}

// readRestorePosition rereads one physical Position through the Media inventory listing.
func readRestorePosition(t *testing.T, lib *library.Library, mediaID, id int64) *library.Position {
	t.Helper()
	positions, err := lib.ListMediaFilePositions(context.Background(), mediaID, "", 100)
	require.NoError(t, err)
	for _, position := range positions {
		if position.ID == id {
			return position
		}
	}
	t.Fatalf("Position %d is missing", id)
	return nil
}

func TestRestoreLatestSelectedVersionReconnectsRegardlessOfCompletionOrder(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	media, file := createMediaFile(t, lib, newTapeMedia("ORDER"), ".", "photo.jpg", []byte("old"), nil)
	older, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("new"))
	_, err = lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "new-photo.jpg", Size: 3, Hash: hash[:], Mode: 0644,
			ModTime: time.Unix(2, 0), WriteTime: time.Now(), Expected: &entity.ExpectedFile{FileId: file.ID,
				Signature: testSignature(hash[:], 3), SizeBytes: 3, Mode: 0644, MtimeNs: 2}})
	})
	require.NoError(t, err)
	latest, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	require.NotEqual(t, older.ID, latest.ID)
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{latest.ID, older.ID}, Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var oldCopy, newCopy Copy
	require.NoError(t, runner.db.First(&oldCopy, "item_id = ?", older.ID).Error)
	oldCandidate := loadTestCopyCandidate(t, runner, &oldCopy)
	require.NoError(t, runner.db.First(&newCopy, "item_id = ?", latest.ID).Error)
	newCandidate := loadTestCopyCandidate(t, runner, &newCopy)
	// Finishing the older version first must not consume the original's empty association slot.
	require.NoError(t, finishRestoreCopy(t, runner, oldCandidate, []byte("old")))
	original, err := readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.Nil(t, original)
	var oldResult File
	require.NoError(t, runner.db.First(&oldResult, oldCopy.ItemID).Error)
	require.NotEqual(t, file.ID, oldResult.ResultDetail.GetResultFileId())
	created, err := lib.GetFile(ctx, oldResult.ResultDetail.GetResultFileId())
	require.NoError(t, err)
	require.Equal(t, entity.NumberedName(file.Name, 1), created.Name)
	require.Equal(t, file.ParentID, created.ParentID)
	require.NoError(t, finishRestoreCopy(t, runner, newCandidate, []byte("new")))
	original, err = readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.Equal(t, newCandidate.TargetPath, original.Path)
	require.Equal(t, latest.Signature, original.Signature)
	summary, err := runner.resultSummary(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, summary.VerifiedFiles)
	require.Zero(t, summary.PendingFiles)
}

func TestRestoreJobCheckpointFailureRequiresExplicitHandling(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	_, file := createMediaFile(t, lib, newTapeMedia("CHECKPOINT"), ".", "file.txt", []byte("saved"), nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	candidate := loadTestCopyCandidate(t, runner, &copy)
	require.NoError(t, runner.db.Callback().Update().Before("gorm:update").Register("test:restore-checkpoint", func(tx *gorm.DB) {
		values, ok := tx.Statement.Dest.(map[string]interface{})
		if tx.Statement.Table == "copies" && ok && values["status"] != nil {
			tx.AddError(fmt.Errorf("injected Job checkpoint failure"))
		}
	}))
	err = finishRestoreCopy(t, runner, candidate, []byte("saved"))
	require.ErrorContains(t, err, "injected Job checkpoint")
	require.NoError(t, runner.db.Callback().Update().Remove("test:restore-checkpoint"))
	original, err := readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.NotNil(t, original)
	// A failed Job checkpoint is reported, never repaired from a permanent receipt.
	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	refused, err := runner.completeOutputs(ctx, []*finishedOutput{{copy: candidate, signature: candidate.Signature, size: candidate.Size}})
	require.NoError(t, err)
	require.Len(t, refused, 1)
	require.ErrorContains(t, refused[0], "already linked")
	require.False(t, output.ResultCompleted)
	require.FileExists(t, runner.restoreTarget(candidate.TargetPath))

}

func TestRestoreCompleteDamagedOutputRequiresExplicitSalvage(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			ctx := context.Background()
			exe, lib := setupTestExecutor(t)
			_, file := createMediaFile(t, lib, newTapeMedia("SALVAGE"), ".", "file.txt", []byte("saved"), nil)
			version, err := lib.LatestFileVersion(ctx, file.ID)
			require.NoError(t, err)
			job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{version.ID}, AllowDamagedCopies: allow,
				Destination: &entity.RestoreDestination{LocationId: 1}})
			require.NoError(t, err)
			waitIndexed(t, exe, job.ID)
			value, err := exe.GetJobRunner(ctx, job.ID)
			require.NoError(t, err)
			runner := value.(*jobRestoreRunner)
			var copy Copy
			require.NoError(t, runner.db.First(&copy).Error)
			candidate := loadTestCopyCandidate(t, runner, &copy)
			err = finishRestoreCopy(t, runner, candidate, []byte("complete but damaged"))
			if allow {
				require.NoError(t, err)
				require.FileExists(t, runner.restoreTarget(candidate.TargetPath))
				var result File
				require.NoError(t, runner.db.First(&result, copy.ItemID).Error)
				require.True(t, result.ResultDamaged)
				require.Zero(t, result.ResultDetail.GetResultFileId())
			} else {
				require.ErrorContains(t, err, "checksum mismatch")
				require.NoFileExists(t, runner.restoreTarget(candidate.TargetPath))
			}
			original, err := readOriginal(ctx, lib, file.ID)
			require.NoError(t, err)
			require.Nil(t, original)
			position := readRestorePosition(t, lib, copy.MediaID, copy.PlacementDetail.GetPositionId())
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.HealthStatus)
			require.NoError(t, runner.publishHealth(ctx, copy.MediaID))
			position = readRestorePosition(t, lib, copy.MediaID, copy.PlacementDetail.GetPositionId())
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, position.HealthStatus)
			summary, err := runner.resultSummary(ctx)
			require.NoError(t, err)
			require.Zero(t, summary.VerifiedFiles)
			if allow {
				require.EqualValues(t, 1, summary.DamagedFiles)
				require.EqualValues(t, 1, summary.UnlinkedFiles)
				require.Zero(t, summary.PendingFiles)
			} else {
				require.EqualValues(t, 1, summary.PendingFiles)
			}
		})
	}
}

func TestRestorePrefersUsableCopiesAndNeverSelectsKnownMissingBytes(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	media, file := createMediaFile(t, lib, newTapeMedia("HEALTH"), ".", "first.txt", []byte("saved"), nil)
	version, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	_, err = lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "second.txt", Size: version.Size, Hash: signatureHash(version.Signature), Mode: 0644,
			Expected: &entity.ExpectedFile{FileId: file.ID, Signature: version.Signature, SizeBytes: version.Size}})
	})
	require.NoError(t, err)
	positions, _, err := lib.ListContentCopies(ctx, version.Signature, 0, 10)
	require.NoError(t, err)
	require.Len(t, positions, 2)
	observe := func(position *library.Position, health entity.PositionHealth) {
		t.Helper()
		require.NoError(t, lib.PublishPositionHealth(ctx, &library.PositionHealthObservation{
			PositionID: position.ID, Health: health, CheckedAtNS: time.Now().UnixNano()}))
	}
	observe(positions[0], entity.PositionHealth_POSITION_HEALTH_DAMAGED)
	observe(positions[1], entity.PositionHealth_POSITION_HEALTH_HEALTHY)
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{version.ID}, AllowDamagedCopies: true,
		Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	require.Equal(t, positions[1].ID, copy.PlacementDetail.GetPositionId(), "usable bytes on one Media win even with salvage enabled")
	observe(positions[1], entity.PositionHealth_POSITION_HEALTH_MISSING)
	observe(positions[0], entity.PositionHealth_POSITION_HEALTH_MISSING)
	newJob, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{version.ID}, AllowDamagedCopies: true,
		Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(newJob.ID) }, 5*time.Second, time.Millisecond)
	newValue, err := exe.GetJobRunner(ctx, newJob.ID)
	require.NoError(t, err)
	newRunner := newValue.(*jobRestoreRunner)
	var config Config
	require.NoError(t, newRunner.db.First(&config, 1).Error)
	require.False(t, config.ManifestFrozen)
	require.ErrorContains(t, newRunner.applySpec(ctx, config.Spec), "no archived copy")
}

func TestRestoreMaintainedSummaryMatchesManifestAggregation(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	_, good := createMediaFile(t, lib, newTapeMedia("SUMMARYA"), ".", "good.txt", []byte("good"), nil)
	_, bad := createMediaFile(t, lib, newTapeMedia("SUMMARYB"), ".", "bad.txt", []byte("saved"), nil)
	_, idle := createMediaFile(t, lib, newTapeMedia("SUMMARYC"), ".", "idle.txt", []byte("idle"), nil)
	var versions []int64
	for _, file := range []*library.File{good, bad, idle} {
		version, err := lib.LatestFileVersion(ctx, file.ID)
		require.NoError(t, err)
		versions = append(versions, version.ID)
	}
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: versions, AllowDamagedCopies: true,
		Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	requireSummary := func(r *jobRestoreRunner, pending int64) *entity.RestoreSummary {
		t.Helper()
		got, err := r.resultSummary(ctx)
		require.NoError(t, err)
		want, err := r.countSummary(ctx)
		require.NoError(t, err)
		require.Equal(t, want.toEntity(), got)
		require.Equal(t, pending, got.PendingFiles)
		return got
	}
	require.True(t, runner.summaryKnown, "indexing counts the summary once")
	requireSummary(runner, 3)

	candidate := func(versionID int64) *copyCandidate {
		var copy Copy
		require.NoError(t, runner.db.First(&copy, "item_id = ?", versionID).Error)
		return loadTestCopyCandidate(t, runner, &copy)
	}
	require.NoError(t, finishRestoreCopy(t, runner, candidate(versions[0]), []byte("good")))
	requireSummary(runner, 2)
	require.NoError(t, finishRestoreCopy(t, runner, candidate(versions[1]), []byte("damaged")))
	require.EqualValues(t, 1, requireSummary(runner, 1).DamagedFiles)

	// A repeated checkpoint replaces the completed item's earlier output facts.
	require.NoError(t, runner.checkpointResults(ctx, []*finishedOutput{{copy: candidate(versions[0]), result: &library.RestoreResult{Outcome: library.RestoreDamaged}}}))
	require.EqualValues(t, 2, requireSummary(runner, 1).DamagedFiles)

	// A reopened idle runner counts its unchanging manifest once.
	requireSummary(&jobRestoreRunner{db: runner.db}, 1)
}
