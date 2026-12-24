package restore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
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
	var fileID, independent int64
	var identities []string
	for _, name := range []string{"first", "second"} {
		_, identity, root := volumesOf(exe).Add(t, name, false)
		require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), content, 0o644))
		_, file := createMediaFile(t, lib, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: name,
			Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}, "", "file.txt", content, nil)
		fileID, identities = file.ID, append(identities, identity)
		if name == "second" {
			require.NoError(t, os.WriteFile(filepath.Join(root, "independent.txt"), []byte("independent"), 0o644))
			media, err := lib.GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_VOLUME, identity)
			require.NoError(t, err)
			_, file := createMediaFile(t, lib, media, "", "independent.txt", []byte("independent"), nil)
			independent = file.ID
		}
	}
	job := createRestoreJob(t, exe, fileID, independent)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(t.Context(), job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copies []Copy
	require.NoError(t, runner.db.Where("placement_path = ?", "file.txt").Order("media_id").Find(&copies).Error)
	require.Len(t, copies, 2)
	candidates := loadTestCopyCandidates(t, runner, copies)
	stageTestOutputs(t, runner, candidates[:1], map[string][]byte{"file.txt": content})

	// While the staged bytes are there, only their own Media completes them. That holds up no other file.
	stored := runRestore(t, runner, readVolumeTarget(exe, identities[1]))
	require.Contains(t, stored.Error, "requires finalization")
	original, err := readOriginal(t.Context(), lib, independent)
	require.NoError(t, err)
	require.NotNil(t, original)
	target := runner.restoreTarget(candidates[0].TargetPath)
	require.NoError(t, os.Remove(target))
	stored = runRestore(t, runner, readVolumeTarget(exe, identities[1]))
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, stored.Status, stored.Error)
	actual, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, content, actual)
}

// TestRestoreChecksOutputsStagedWithoutMedia changes outputs made from the scratch directories before the
// operation that would publish them, which is any, also one that loads the Media of other files.
func TestRestoreChecksOutputsStagedWithoutMedia(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	for _, loaded := range []bool{false, true} {
		t.Run(fmt.Sprintf("Media loaded=%t", loaded), func(t *testing.T) {
			f := newSeriesFixture(t, 2, 2, 64<<10)
			f.member(onVolume, f.files(10_000, 20_000)...)
			paths, verified := f.paths(1), int64(1)
			if loaded {
				f.member(onVolume, f.files(10_000)...)
				paths, verified = append(paths, f.paths(2)...), 2
			}
			f.lose(1)

			// The destination refuses the files at the end of preparation, so both wait without a Media.
			require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o500))
			r := f.restore(false, paths...)
			require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o700))
			rows, err := r.runner.loadReadyRows(t.Context(), 0, 10)
			require.NoError(t, err)
			candidates, err := r.runner.copyCandidates(t.Context(), rows)
			require.NoError(t, err)
			require.Len(t, candidates, 2)
			for _, candidate := range candidates {
				candidate.MediaID = scratchMediaID
			}
			stageTestOutputs(t, r.runner, candidates, r.content)
			missing, changed := r.runner.restoreTarget(candidates[0].TargetPath), r.runner.restoreTarget(candidates[1].TargetPath)
			require.NoError(t, os.Remove(missing))
			require.NoError(t, os.WriteFile(changed, make([]byte, candidates[1].Size), 0o600))

			if loaded {
				r.start(2)
			} else {
				_, err = (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true})
				require.NoError(t, err)
			}
			job := r.settled()
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
			require.Contains(t, job.Error, "Restore output changed")
			require.Equal(t, verified, r.summary().VerifiedFiles)
			require.EqualValues(t, 1, r.summary().PendingFiles)
			require.NoError(t, os.Remove(changed))
			r.finishWithoutMedia()
			r.check(r.paths...)
		})
	}
}

// TestRestorePublishesWhatALostMediaLeftComplete marks a member lost whose restored file was complete but had no
// result, because the Library refused it or the Media did not finalize. No Media is read for that file again.
func TestRestorePublishesWhatALostMediaLeftComplete(t *testing.T) {
	restored := func(t *testing.T, r *seriesRestore, job *executor.Job, path string) {
		t.Helper()
		require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
		require.Empty(t, job.Error)
		require.Empty(t, r.needs())
		require.EqualValues(t, 0, r.summary().GetFailedFiles())
		var file File
		require.NoError(t, r.runner.db.First(&file).Error)
		require.NotZero(t, file.ResultDetail.GetResultFileId(), "the Library has the restored file")
		content, err := os.ReadFile(r.runner.restoreTarget(file.Path))
		require.NoError(t, err)
		require.Equal(t, r.content[path], content)
	}
	withoutMedia := func(t *testing.T, r *seriesRestore) *executor.Job {
		t.Helper()
		_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true})
		require.NoError(t, err)
		return r.settled()
	}

	// Members 3 to 5 lost leave nothing to rebuild the file from; member 3 alone does.
	for name, lost := range map[string][]int{"rebuild possible": {3}, "nothing else": {3, 4, 5}} {
		t.Run("refused, "+name, func(t *testing.T) {
			f := written(t, 2, 2, 5, 64<<10)
			path := f.paths(3)[0]
			r := f.restore(false, path)
			var file File
			require.NoError(t, r.runner.db.First(&file).Error)
			other := &library.File{Name: "other", Kind: entity.FileKind_FILE_KIND_REGULAR}
			require.NoError(t, f.lib.SaveFile(t.Context(), other))
			occupied := &library.FileLocation{FileID: other.ID, LocationID: 1, Path: filepath.Dir(r.runner.destination.Path + "/" + file.Path), Mode: 0o644}
			require.NoError(t, f.db.Create(occupied).Error)
			require.Contains(t, r.load(3).Error, "is an indexed file")
			f.lose(lost...)

			// As long as the Library refuses it, the file stays as it is, with the reason.
			job := withoutMedia(t, r)
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
			require.Contains(t, job.Error, "is an indexed file")
			require.Equal(t, []int{3}, r.needs())
			require.NoError(t, f.db.Delete(occupied).Error)
			restored(t, r, withoutMedia(t, r), path)
		})
	}

	stage := func(t *testing.T, r *seriesRestore, number int) {
		t.Helper()
		var rows []*Copy
		require.NoError(t, r.runner.db.Where("media_id = ? AND rebuild = ?", r.members[number-1].media.ID, false).Find(&rows).Error)
		candidates, err := r.runner.copyCandidates(t.Context(), rows)
		require.NoError(t, err)
		stageTestOutputs(t, r.runner, candidates, r.content)
		require.NoError(t, r.runner.resetHealth(t.Context(), r.members[number-1].media.ID))
	}
	t.Run("not finalized, another Media loaded", func(t *testing.T) {
		f := written(t, 2, 2, 5, 64<<10)
		path := f.paths(3)[0]
		device, identity, root := f.volumes.Add(t, "plain", false)
		require.NoError(t, os.WriteFile(filepath.Join(root, "plain.bin"), f.content[path], 0o644))
		createMediaFile(t, f.lib, &library.Media{Kind: onVolume, Identity: identity, Name: "plain", Profile: entity.NewVolumeProfile("SN-plain", false)}, "", "plain.bin", f.content[path], nil)
		r := f.restore(false, path)
		stage(t, r, 3)
		f.lose(3)
		_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, Target: &entity.ReadMediaTarget{Kind: onVolume, Device: device}})
		require.NoError(t, err)
		restored(t, r, r.settled(), path)
	})
	t.Run("not finalized and changed since", func(t *testing.T) {
		f := written(t, 2, 2, 5, 64<<10)
		path := f.paths(3)[0]
		r := f.restore(false, path)
		stage(t, r, 3)
		f.lose(3)
		var file File
		require.NoError(t, r.runner.db.First(&file).Error)
		require.NoError(t, os.Remove(r.runner.restoreTarget(file.Path)))
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, withoutMedia(t, r).Status)
		require.NotEmpty(t, r.needs())
		require.NotContains(t, r.needs(), 3)
	})
	t.Run("made without a Media, series deleted", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes everywhere")
		}
		f := newSeriesFixture(t, 2, 2, 64<<10)
		f.member(onVolume, f.files(10_000)...)
		f.lose(1)
		path := f.paths(1)[0]
		require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o500))
		r := f.restore(false, path)
		require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o700))
		rows, err := r.runner.loadReadyRows(t.Context(), 0, 10)
		require.NoError(t, err)
		candidates, err := r.runner.copyCandidates(t.Context(), rows)
		require.NoError(t, err)
		candidates[0].MediaID = scratchMediaID
		stageTestOutputs(t, r.runner, candidates, r.content)
		f.deleteMembers(1)
		restored(t, r, withoutMedia(t, r), path)
	})
}
