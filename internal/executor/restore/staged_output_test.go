package restore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// stageTestOutputs leaves the outputs of copies as an attempt does whose Media then failed to finalize.
func stageTestOutputs(t *testing.T, runner *jobRestoreRunner, copies []*copyCandidate, contents map[string][]byte) {
	t.Helper()
	for _, copy := range copies {
		require.NoError(t, runner.beginOutput(context.Background(), copy))
		writeOutput(t, runner, copy, contents[copy.MediaPath])
		require.NoError(t, completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
			Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath)}}}))
	}
}

// TestRestoreChecksStagedOutputsAgain changes an output between the attempt that staged it and the next one
// of its Media, which must never publish it as the selected version.
func TestRestoreChecksStagedOutputsAgain(t *testing.T) {
	contents := map[string][]byte{"changed.txt": []byte("saved"), "kept.txt": []byte("other")}
	for _, fixture := range []struct {
		name   string
		change func(t *testing.T, target string)
		// failure is the reason of the item, empty when the same attempt restores it.
		failure string
	}{
		{name: "missing", change: func(t *testing.T, target string) { require.NoError(t, os.Remove(target)) }},
		{name: "empty", change: func(t *testing.T, target string) { require.NoError(t, os.WriteFile(target, nil, 0o600)) }},
		{name: "other content", failure: "Restore output changed",
			change: func(t *testing.T, target string) { require.NoError(t, os.WriteFile(target, make([]byte, 5), 0o600)) }},
		{name: "unreadable", failure: "permission denied", change: func(t *testing.T, target string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			require.NoError(t, os.Chmod(target, 0))
		}},
	} {
		for _, stage := range []entity.RestoreOutputStage{entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED} {
			t.Run(fixture.name+" "+stage.String(), func(t *testing.T) {
				runner, target, copies := setupVolumeRestore(t, "staged", contents)
				stageTestOutputs(t, runner, copies, contents)
				require.NoError(t, runner.db.Model(&File{}).Where("1 = 1").Update("output_stage", stage).Error)
				byName := make(map[string]*copyCandidate)
				for _, copy := range copies {
					byName[copy.MediaPath] = copy
				}
				changed, kept := byName["changed.txt"], byName["kept.txt"]
				filename := runner.restoreTarget(changed.TargetPath)
				fixture.change(t, filename)

				// The unchanged output is published whatever happens to the changed one.
				job := runRestore(t, runner, target)
				original, err := readOriginal(t.Context(), runner.exe.Lib(), kept.FileID)
				require.NoError(t, err)
				require.NotNil(t, original)

				if fixture.failure != "" {
					// The changed one fails alone, and nothing calls it restored.
					require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
					require.Contains(t, job.Error, fixture.failure)
					var output File
					require.NoError(t, runner.db.First(&output, changed.ItemID).Error)
					require.False(t, output.staged())
					require.False(t, output.ResultCompleted)
					require.Contains(t, output.ResultDetail.GetMessage(), fixture.failure)
					original, err := readOriginal(t.Context(), runner.exe.Lib(), changed.FileID)
					require.NoError(t, err)
					require.Nil(t, original)

					// Once the user has moved it away, the file is read again.
					require.NoError(t, os.Remove(filename))
					job = runRestore(t, runner, target)
				}
				require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
				require.Empty(t, job.Error)
				actual, err := os.ReadFile(filename)
				require.NoError(t, err)
				require.Equal(t, contents[filepath.Base(changed.MediaPath)], actual)
				original, err = readOriginal(t.Context(), runner.exe.Lib(), changed.FileID)
				require.NoError(t, err)
				require.NotNil(t, original)
				require.Equal(t, changed.Signature, original.Signature)
			})
		}
	}
}

// TestRestoreChecksStagedOutputsTheReadNeverReaches finalizes a Media whose read stopped at once: what an
// earlier attempt staged from it is published only as far as it still holds the verified bytes.
func TestRestoreChecksStagedOutputsTheReadNeverReaches(t *testing.T) {
	contents := map[string][]byte{"changed.txt": []byte("saved"), "kept.txt": []byte("other")}
	runner, _, copies := setupVolumeRestore(t, "stopped", contents)
	stageTestOutputs(t, runner, copies, contents)
	for _, copy := range copies {
		if copy.MediaPath == "changed.txt" {
			require.NoError(t, os.WriteFile(runner.restoreTarget(copy.TargetPath), make([]byte, 5), 0o600))
		}
	}

	require.NoError(t, runner.checkStaged(t.Context(), copies[0].MediaID))
	require.NoError(t, runner.finalizeOutputs(t.Context(), copies[0].MediaID))
	for _, copy := range copies {
		var output File
		require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
		require.Equal(t, copy.MediaPath == "kept.txt", output.ResultCompleted, copy.MediaPath)
	}
}

// TestRestoreReadsAnotherCopyOfALostStagedOutput deletes an output whose Media never finalized. Another
// Media with the same content then restores the file, instead of asking for the first one.
func TestRestoreReadsAnotherCopyOfALostStagedOutput(t *testing.T) {
	exe, lib := setupTestExecutor(t)
	content := []byte("saved")
	var fileID int64
	var identities []string
	for _, name := range []string{"first", "second"} {
		_, identity, root := volumesOf(exe).Add(t, name, false)
		require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), content, 0o644))
		_, file := createMediaFile(t, lib, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: name,
			Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}, "", "file.txt", content, nil)
		fileID, identities = file.ID, append(identities, identity)
	}
	job := createRestoreJob(t, exe, fileID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(t.Context(), job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copies []Copy
	require.NoError(t, runner.db.Order("media_id").Find(&copies).Error)
	require.Len(t, copies, 2)
	candidates := loadTestCopyCandidates(t, runner, copies)
	stageTestOutputs(t, runner, candidates[:1], map[string][]byte{"file.txt": content})

	// While the staged bytes are there, only their own Media completes them.
	stored := runRestore(t, runner, readVolumeTarget(exe, identities[1]))
	require.Contains(t, stored.Error, "requires finalization")
	target := runner.restoreTarget(candidates[0].TargetPath)
	require.NoError(t, os.Remove(target))
	stored = runRestore(t, runner, readVolumeTarget(exe, identities[1]))
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, stored.Status, stored.Error)
	actual, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, content, actual)
}
