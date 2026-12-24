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
	"google.golang.org/protobuf/proto"
)

func TestRestoreReservesIndependentPathsForMultipleVersions(t *testing.T) {
	// Give an independently organized File two confirmed archived contents.
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	media, file := createMediaFile(t, lib, newTapeMedia("VERSIONS"), ".", "draft.txt", []byte("first"), nil)
	hash := sha256.Sum256([]byte("second"))
	_, err := lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{
			Path: "renamed-second-copy.txt", Size: 6, Hash: hash[:], Mode: 0644,
			ModTime: time.Unix(2, 0), WriteTime: time.Unix(3, 0),
			Expected: &entity.ExpectedFile{FileId: file.ID, Signature: testSignature(hash[:], 6),
				SizeBytes: 6, Mode: 0600, MtimeNs: 4},
		})
	})
	require.NoError(t, err)
	versions, _, err := lib.ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 2)
	spec := &entity.RestoreJobSpec{FileVersionIds: []int64{versions[0].ID, versions[0].ID, versions[1].ID}, Destination: &entity.RestoreDestination{LocationId: 1}}
	job, err := Create(ctx, exe, 0, spec)
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)

	// Repeated selection is deduplicated; distinct contents must not silently share an output.
	var count int64
	require.NoError(t, runner.db.Model(&Copy{}).Count(&count).Error)
	require.EqualValues(t, 2, count)
	var outputs []File
	require.NoError(t, runner.db.Order("item_id").Find(&outputs).Error)
	require.Len(t, outputs, 2)
	require.Equal(t, "Unforged/VERSIONS/draft.txt", outputs[0].Path)
	require.Equal(t, "Unforged/VERSIONS/"+entity.NumberedName("draft.txt", 1), outputs[1].Path)
	var selected File
	require.NoError(t, runner.db.Where("file_id = ?", file.ID).First(&selected).Error)
	require.Equal(t, file.ParentID, selected.Selected.GetParentId())
	require.Equal(t, file.Name, selected.Selected.GetName())

	// Reindexing uses the durable reservations rather than allocating additional suffixes.
	var config Config
	require.NoError(t, runner.db.First(&config, 1).Error)
	require.True(t, config.ManifestFrozen)
	require.NoError(t, runner.applySpec(ctx, config.Spec))
	var retried []File
	require.NoError(t, runner.db.Order("item_id").Find(&retried).Error)
	require.Equal(t, outputs, retried)
}

func TestRestoreTakesTheFirstUsableCopyOfEachMedia(t *testing.T) {
	// More Files than a page share one content, which one Media holds more often than a query returns rows, its first
	// copy damaged. Another Media holds one damaged copy.
	ctx := context.Background()
	const files = 1100
	for _, allowDamaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow damaged=%t", allowDamaged), func(t *testing.T) {
			exe, lib, db := setupTestExecutorWithLibraryDB(t)
			hash := sha256.Sum256([]byte("repeated"))
			commit := func(identity string, count int) *library.Media {
				media, err := lib.CommitMedia(ctx, newTapeMedia(identity), func(_ context.Context, yield func(*library.MediaFile) error) error {
					for index := range count {
						if err := yield(&library.MediaFile{Path: fmt.Sprintf("%04d.txt", index), Size: 8, Hash: hash[:], Mode: 0o644,
							ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0)}); err != nil {
							return err
						}
					}
					return nil
				})
				require.NoError(t, err)
				return media
			}
			many, one := commit("MANY", files), commit("ONE", 1)
			_, err := lib.ImportArchivePositionSelection(ctx, nil, &many.ID)
			require.NoError(t, err)
			damaged := func(media *library.Media) {
				require.NoError(t, db.Model(&library.Position{}).Where("media_id = ? AND path = ?", media.ID, "0000.txt").
					Update("health_status", entity.PositionHealth_POSITION_HEALTH_DAMAGED).Error)
			}
			damaged(many)
			damaged(one)
			folder, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/MANY")
			require.NoError(t, err)
			job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{AllowDamagedCopies: allowDamaged, Destination: &entity.RestoreDestination{LocationId: 1},
				Selections: []*entity.FileSelection{{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: folder.ID}}}}})
			require.NoError(t, err)
			waitIndexed(t, exe, job.ID)
			value, err := exe.GetJobRunner(ctx, job.ID)
			require.NoError(t, err)

			var copies []Copy
			require.NoError(t, value.(*jobRestoreRunner).db.Order("item_id, media_id").Find(&copies).Error)
			want := []Copy{{MediaID: many.ID, PlacementPath: "0001.txt"}}
			if allowDamaged {
				want = append(want, Copy{MediaID: one.ID, PlacementPath: "0000.txt", Failed: true})
			}
			require.Len(t, copies, files*len(want))
			for index, copy := range copies {
				expected := want[index%len(want)]
				require.Equal(t, copies[index-index%len(want)].ItemID, copy.ItemID)
				require.Equal(t, expected.MediaID, copy.MediaID)
				require.Equal(t, expected.PlacementPath, copy.PlacementPath)
				require.Equal(t, expected.Failed, copy.Failed)
			}
		})
	}
}

func TestRestoreCompletionIsPerItemNotFile(t *testing.T) {
	// Seed separate restore items of the same File, as supported by frozen migrated manifests.
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	content := []byte("first")
	media, file := createMediaFile(t, lib, newTapeMedia("VERSIONS"), ".", "draft.txt", content, nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var firstRow Copy
	require.NoError(t, runner.db.First(&firstRow).Error)
	first := loadTestCopyCandidate(t, runner, &firstRow)
	secondRow := firstRow
	secondRow.ID, secondRow.ItemID = 0, first.ItemID+1
	require.NoError(t, runner.db.Create(&secondRow).Error)
	var secondFile File
	require.NoError(t, runner.db.First(&secondFile, first.ItemID).Error)
	secondFile.Selected = proto.Clone(secondFile.Selected).(*entity.RestoreSelected)
	secondFile.ItemID, secondFile.Selected.FileVersionId, secondFile.Path = secondRow.ItemID, first.FileVersionID+1, "another-version.txt"
	require.NoError(t, runner.db.Create(&secondFile).Error)
	session := &testReadSession{root: "/mounted"}
	resolved, err := session.Source(mediapkg.ReadRequest{Path: first.MediaPath})
	source := resolved.Path
	require.NoError(t, err)
	target := runner.restoreTarget(first.TargetPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0755))
	require.NoError(t, os.WriteFile(target, content, 0644))

	// A valid transfer completion cannot complete another content item merely sharing its File ID.
	require.NoError(t, completeTestCopy(t, runner, first, source, target, signatureHash(first.Signature), content))
	require.NoError(t, runner.finalizeOutputs(ctx, media.ID))
	require.NoError(t, runner.db.First(&firstRow, first.ID).Error)
	require.NoError(t, runner.db.First(&secondRow, secondRow.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_COMPLETED, firstRow.Status)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, secondRow.Status)
	stored, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, stored.Status)
	runner.progress.Drop()
	progress := runner.progress.Get().ToEntity()
	require.EqualValues(t, 2, progress.TotalFileCount)
	require.EqualValues(t, 1, progress.CopiedFileCount)
}

func TestRestoreFileOwnsOneOutcomeAcrossMediaCandidates(t *testing.T) {
	// A second archived copy supplies another read choice, not another output.
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	content := []byte("shared")
	_, file := createMediaFile(t, lib, newTapeMedia("PRIMARY"), ".", "shared.txt", content, nil)
	version, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	_, err = lib.CommitMedia(ctx, newTapeMedia("SECONDARY"), func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "copy.txt", Hash: signatureHash(version.Signature), Size: version.Size, Mode: 0644,
			Expected: &entity.ExpectedFile{FileId: file.ID, Signature: version.Signature, SizeBytes: version.Size}})
	})
	require.NoError(t, err)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var files []File
	require.NoError(t, runner.db.Find(&files).Error)
	require.Len(t, files, 1)
	var copies []Copy
	require.NoError(t, runner.db.Order("id").Find(&copies).Error)
	require.Len(t, copies, 2)
	candidates := loadTestCopyCandidates(t, runner, copies)
	require.Equal(t, candidates[0].TargetPath, candidates[1].TargetPath)

	// Reading either candidate completes the single item and both alternatives.
	require.NoError(t, finishRestoreCopy(t, runner, candidates[1], content))
	var pending int64
	require.NoError(t, runner.db.Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error)
	require.Zero(t, pending)
	summary, err := runner.resultSummary(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, summary.VerifiedFiles)
	require.NoError(t, runner.db.Find(&files).Error)
	require.Len(t, files, 1)
	require.True(t, files[0].ResultCompleted)
}
