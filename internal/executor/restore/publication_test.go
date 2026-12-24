package restore

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRestoreResultCheckpointFailureRetainsPendingOutputForRetry(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	_, identity, root := volumesOf(exe).Add(t, "finalize", false)
	content := []byte("saved")
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), content, 0644))
	_, file := createMediaFile(t, lib, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity,
		Name: "Finalize", Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}, ".", "file.txt", content, nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	attempt := func() error {
		result := make(chan error, 1)
		require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_RESTORE, func(runCtx context.Context, value executor.Runner) error {
			err := value.(*jobRestoreRunner).restore(runCtx, &entity.RestoreMediaRequest{Id: job.ID, Target: readVolumeTarget(exe, identity)})
			result <- err
			return err
		}))
		select {
		case err := <-result:
			require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("Restore attempt did not return")
			return nil
		}
	}
	// Fail the durable result checkpoint after the engine has produced complete output bytes.
	require.NoError(t, runner.db.Callback().Create().Before("gorm:create").Register("test:fail-result-checkpoint", func(tx *gorm.DB) {
		output, ok := tx.Statement.Dest.(*File)
		if tx.Statement.Table == "files" && ok && output.staged() {
			tx.AddError(errors.New("injected result checkpoint failure"))
		}
	}))
	err = attempt()
	require.Error(t, err)
	require.NoError(t, runner.db.Callback().Create().Remove("test:fail-result-checkpoint"))
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	candidate := loadTestCopyCandidate(t, runner, &copy)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, copy.Status)
	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.False(t, output.staged())
	require.NotEqual(t, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED, output.OutputStage)
	require.False(t, output.ResultCompleted)
	original, err := readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.Nil(t, original)
	require.FileExists(t, runner.restoreTarget(candidate.TargetPath))

	// A later attempt verifies and checkpoints these bytes through the selected Media attempt;
	// it does not treat this Job's output as an unrelated preexisting file.
	var config Config
	require.NoError(t, runner.db.First(&config, 1).Error)
	require.NoError(t, runner.applySpec(ctx, config.Spec))
	original, err = readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.Nil(t, original)
	require.NoError(t, attempt())
	original, err = readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.NotNil(t, original)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COMPLETED, runner.Phase())
}

func TestRestoreCandidateRemainsUniqueAfterPartialReservationsAndArchiveDateChange(t *testing.T) {
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	media, file := createMediaFile(t, lib, newTapeMedia("CHOICE"), ".", "file.txt", []byte("old"), nil)
	oldVersion, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	hash := sha256.Sum256([]byte("new"))
	_, err = lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "new.txt", Size: 3, Hash: hash[:], Mode: 0644, WriteTime: time.Now(),
			Expected: &entity.ExpectedFile{FileId: file.ID, Signature: testSignature(hash[:], 3), SizeBytes: 3}})
	})
	require.NoError(t, err)
	latest, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{oldVersion.ID, latest.ID}, Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	// Reproduce a durable prefix of reservations, followed by newer archive metadata on a missing item.
	require.NoError(t, runner.db.Model(&File{}).Where("item_id = ?", oldVersion.ID).Update("path", "").Error)
	_, err = lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "old-again.txt", Size: oldVersion.Size, Hash: signatureHash(oldVersion.Signature), Mode: 0644, WriteTime: time.Now().Add(time.Hour),
			Expected: &entity.ExpectedFile{FileId: file.ID, Signature: oldVersion.Signature, SizeBytes: oldVersion.Size}})
	})
	require.NoError(t, err)
	var config Config
	require.NoError(t, runner.db.First(&config, 1).Error)
	require.NoError(t, runner.applySpec(ctx, config.Spec))
	var files, selected []File
	require.NoError(t, runner.db.Find(&files).Error)
	for _, file := range files {
		if file.Selected.GetReconnect() {
			selected = append(selected, file)
		}
	}
	require.Len(t, selected, 1)
	require.Equal(t, latest.ID, selected[0].Selected.GetFileVersionId())
}

func TestRestoreRefusesCandidateWhoseMediaRecordChanged(t *testing.T) {
	// Restore identifies its Media itself before the read: a Library record that no longer has the
	// frozen candidate's profile is refused before any Session opens, and the copy stays pending.
	ctx := context.Background()
	exe, lib, libraryDB := setupTestExecutorWithLibraryDB(t)
	_, identity, root := volumesOf(exe).Add(t, "changed", false)
	content := []byte("saved")
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), content, 0644))
	media, file := createMediaFile(t, lib, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity,
		Name: "Changed", Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}, ".", "file.txt", content, nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	require.NoError(t, libraryDB.Model(&library.Media{}).Where("id = ?", media.ID).
		Update("profile", entity.NewVolumeProfile("other", false)).Error)

	result := make(chan error, 1)
	require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_RESTORE, func(runCtx context.Context, value executor.Runner) error {
		err := value.(*jobRestoreRunner).restore(runCtx, &entity.RestoreMediaRequest{Id: job.ID, Target: readVolumeTarget(exe, identity)})
		result <- err
		return err
	}))
	select {
	case err = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("Restore attempt did not return")
	}
	require.ErrorContains(t, err, "differs from the frozen expectation")
	require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, copy.Status)
}
