package restore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestRestorePublishesAroundOutputsThatFail finishes more outputs than one page holds. The user deleted one of
// the first page and the Library refuses one of each page; every other output gets its result.
func TestRestorePublishesAroundOutputsThatFail(t *testing.T) {
	const count, deleted = publicationPage + 20, 3
	refused := []int{5, publicationPage + 7}
	ctx := context.Background()
	exe, lib, db := setupTestExecutorWithLibraryDB(t)
	stored, err := lib.CommitMedia(ctx, newTapeMedia("PAGES1"), func(_ context.Context, yield func(*library.MediaFile) error) error {
		for index := range count {
			content := fmt.Appendf(nil, "content %d", index)
			hash := sha256.Sum256(content)
			if err := yield(&library.MediaFile{Path: fmt.Sprintf("file%03d.txt", index), Size: int64(len(content)), Mode: 0o644,
				ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0), Hash: hash[:]}); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	positions, err := lib.ListMediaFilePositions(ctx, stored.ID, "", count)
	require.NoError(t, err)
	var positionIDs, ids []int64
	for _, position := range positions {
		positionIDs = append(positionIDs, position.ID)
	}
	_, err = lib.ImportArchivePositions(ctx, positionIDs)
	require.NoError(t, err)
	require.NoError(t, db.Model(&library.FileVersion{}).Order("file_id").Pluck("file_id", &ids).Error)
	require.Len(t, ids, count)
	job := createRestoreJob(t, exe, ids...)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)

	// Every output is complete and waits for its result.
	var copies []Copy
	require.NoError(t, runner.db.Order("item_id").Find(&copies).Error)
	require.Len(t, copies, count)
	candidates := loadTestCopyCandidates(t, runner, copies)
	for _, candidate := range candidates {
		target := runner.restoreTarget(candidate.TargetPath)
		require.NoError(t, os.MkdirAll(path.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, make([]byte, candidate.Size), 0o600))
		require.NoError(t, runner.beginOutput(ctx, candidate))
		require.NoError(t, runner.stageOutput(ctx, candidate, candidate.Signature, candidate.Size, false))
	}

	// Another File's original has the paths of two outputs.
	var occupied []*library.FileLocation
	for index, position := range refused {
		other := &library.File{Name: fmt.Sprintf("other%d", index), Kind: entity.FileKind_FILE_KIND_REGULAR}
		require.NoError(t, lib.SaveFile(ctx, other))
		occupied = append(occupied, &library.FileLocation{FileID: other.ID, LocationID: 1, Path: candidates[position].TargetPath, Mode: 0o644})
	}
	require.NoError(t, db.Create(&occupied).Error)
	gone := runner.restoreTarget(candidates[deleted].TargetPath)
	require.NoError(t, os.Remove(gone))
	err = runner.finalizeOutputs(ctx, candidates[0].MediaID)
	require.ErrorContains(t, err, "3 restored files")
	require.ErrorContains(t, err, candidates[deleted].TargetPath)
	unfinished := func() map[int64]string {
		var files []File
		require.NoError(t, runner.db.Where("result_completed = ?", false).Find(&files).Error)
		reasons := make(map[int64]string)
		for _, file := range files {
			require.Equal(t, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED, file.OutputStage)
			reasons[file.ItemID] = file.ResultDetail.GetMessage()
		}
		return reasons
	}
	reasons := unfinished()
	require.Len(t, reasons, 3)
	require.Contains(t, reasons[candidates[deleted].ItemID], "no such file")
	for _, position := range refused {
		require.Contains(t, reasons[candidates[position].ItemID], "already linked")
	}

	// Once the obstacles are gone, those outputs follow.
	require.NoError(t, db.Delete(&occupied).Error)
	require.NoError(t, os.WriteFile(gone, make([]byte, candidates[deleted].Size), 0o600))
	require.NoError(t, runner.finalizeOutputs(ctx, candidates[0].MediaID))
	require.Empty(t, unfinished())
	for _, id := range ids {
		original, err := readOriginal(ctx, lib, id)
		require.NoError(t, err)
		require.NotNil(t, original)
	}
}

// TestRestorePublicationEndsWithoutTheLibraryOrTheDestination takes away what every output needs: the
// attempt ends with that error, and no output is blamed for it.
func TestRestorePublicationEndsWithoutTheLibraryOrTheDestination(t *testing.T) {
	exe, lib, db := setupTestExecutorWithLibraryDB(t)
	media, file := createMediaFile(t, lib, newTapeMedia("UNAVAILABLE"), ".", "file.txt", []byte("saved"), nil)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(t.Context(), job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	stageTestOutputs(t, runner, []*copyCandidate{loadTestCopyCandidate(t, runner, &copy)}, map[string][]byte{"file.txt": []byte("saved")})
	requirePending := func() {
		var output File
		require.NoError(t, runner.db.First(&output).Error)
		require.False(t, output.ResultCompleted)
		require.Empty(t, output.ResultDetail.GetMessage())
	}

	unavailable := errors.New("the Library is unavailable")
	const callback = "test:library-unavailable"
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) { _ = tx.AddError(unavailable) }))
	require.ErrorIs(t, runner.finalizeOutputs(t.Context(), media.ID), unavailable)
	require.NoError(t, db.Callback().Create().Remove(callback))
	requirePending()

	root := runner.destination.RootPath
	require.NoError(t, os.Rename(root, root+"-away"))
	require.Error(t, runner.finalizeOutputs(t.Context(), media.ID))
	requirePending()

	require.NoError(t, os.Rename(root+"-away", root))
	require.NoError(t, runner.finalizeOutputs(t.Context(), media.ID))
}

// TestRestorePreparationKeepsARefusedOutputPending finds the content of one of two files at its path already,
// below a directory that the Library still knows as another File's original.
func TestRestorePreparationKeepsARefusedOutputPending(t *testing.T) {
	exe, lib, db := setupTestExecutorWithLibraryDB(t)
	_, refused := createMediaFile(t, lib, newTapeMedia("REFUSED"), ".", "file.txt", []byte("refused"), nil)
	_, taken := createMediaFile(t, lib, newTapeMedia("TAKEN"), ".", "file.txt", []byte("taken"), nil)
	for directory, content := range map[string]string{"REFUSED": "refused", "TAKEN": "taken"} {
		target := filepath.Join(exe.Paths().Target, "Unforged", directory, "file.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		require.NoError(t, os.WriteFile(target, []byte(content), 0o600))
	}
	other := &library.File{Name: "other", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(t.Context(), other))
	require.NoError(t, db.Create(&library.FileLocation{FileID: other.ID, LocationID: 1, Path: "Unforged/REFUSED", Mode: 0o644}).Error)

	job := createRestoreJob(t, exe, refused.ID, taken.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(t.Context(), job.ID)
	require.NoError(t, err)
	var files []File
	require.NoError(t, value.(*jobRestoreRunner).db.Find(&files).Error)
	require.Len(t, files, 2)
	for _, file := range files {
		require.Equal(t, file.FileID == taken.ID, file.ResultCompleted)
		if file.FileID == refused.ID {
			require.Contains(t, file.ResultDetail.GetMessage(), "indexed file")
		}
	}
}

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
