package restore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

func TestRestoreFailedMediaAttemptSettlesPhaseAndReopens(t *testing.T) {
	// Freeze a saved copy whose physical file is unavailable when the Media attempt starts.
	ctx := context.Background()
	content := []byte("saved")
	runner, target, _ := setupVolumeRestore(t, "failure", map[string][]byte{"file.txt": content})
	t.Cleanup(func() { _ = runner.Close() })
	exe := runner.exe
	filename := filepath.Join(volumesOf(exe).Dir(volumesOf(exe).Identity(target.Device)), "file.txt")
	require.NoError(t, os.Remove(filename))
	api := &service{exe: exe}
	request := &entity.RestoreMediaRequest{Id: runner.job.ID, Target: target}
	release, acquired := exe.Queue().TryAcquire(devicepkg.VolumeKey(volumesOf(exe).Identity(target.Device)))
	require.True(t, acquired)
	defer func() { release() }()
	_, err := api.RestoreMedia(ctx, request)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		stored, err := exe.GetJob(ctx, runner.job.ID)
		return err == nil && stored.Phase == entity.JobPhase_JOB_PHASE_QUEUED
	}, 5*time.Second, time.Millisecond)
	queued, err := api.GetProgress(ctx, &entity.GetRestoreJobProgressRequest{Id: runner.job.ID})
	require.NoError(t, err)
	require.Equal(t, entity.JobPhase_JOB_PHASE_QUEUED, queued.Progress.GetStage().GetPhase())
	release()
	release = func() {}
	require.Eventually(t, func() bool { return !exe.IsRunning(runner.job.ID) }, 5*time.Second, time.Millisecond)
	failed, err := exe.GetJob(ctx, runner.job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, failed.Status)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, failed.Checkpoint)
	require.Contains(t, failed.Error, "inspect Media path failed")
	progress, err := api.GetProgress(ctx, &entity.GetRestoreJobProgressRequest{Id: runner.job.ID})
	require.NoError(t, err)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, progress.Progress.GetStage().GetPhase())
	require.True(t, progress.Progress.TotalKnown)

	// Reopening retains the prepared manifest; public progress still exposes no live phase.
	reopened, err := newRunner(ctx, exe, failed)
	require.NoError(t, err)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED,
		reopened.(*jobRestoreRunner).progressSnapshot().GetStage().GetPhase())
	require.NoError(t, reopened.Close())

	// Restoring the same physical copy permits another explicit attempt through the cached runner.
	require.NoError(t, os.WriteFile(filename, content, 0o644))
	_, err = api.RestoreMedia(ctx, request)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(runner.job.ID) }, 5*time.Second, time.Millisecond)
	completed, err := exe.GetJob(ctx, runner.job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, completed.Status, completed.Error)

	// Each attempt appended one line to the Job's Media record, in order.
	records := readMediaRecords(t, exe, runner.job.ID)
	require.Len(t, records, 2)
	for _, record := range records {
		require.Equal(t, "restore", record["operation"])
		require.Equal(t, "volume", record["kind"])
		require.Equal(t, target.Device, record["device"])
		require.Equal(t, "failure", record["name"])
		require.Equal(t, records[0]["media_id"], record["media_id"])
		require.Positive(t, record["media_id"])
		require.NotContains(t, record, "mode")
	}
	require.Contains(t, records[0]["error"], "inspect Media path failed")
	require.Zero(t, records[0]["file_count"])
	require.NotContains(t, records[1], "error")
	require.Equal(t, float64(1), records[1]["file_count"])
	require.Equal(t, float64(len(content)), records[1]["bytes"])
}

func TestRestoreMediaRecordFailureBeforeTheMediaIsKnown(t *testing.T) {
	// A device that is not configured fails before any Media record is read; the failure is recorded.
	ctx := context.Background()
	runner, target, _ := setupVolumeRestore(t, "unknown-device", map[string][]byte{"file.txt": []byte("saved")})
	t.Cleanup(func() { _ = runner.Close() })
	exe := runner.exe
	missing := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: "/dev/unconfigured", ScriptGroup: target.ScriptGroup}
	_, err := (&service{exe: exe}).RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: runner.job.ID, Target: missing})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(runner.job.ID) }, 5*time.Second, time.Millisecond)

	records := readMediaRecords(t, exe, runner.job.ID)
	require.Len(t, records, 1)
	require.Equal(t, "restore", records[0]["operation"])
	require.Equal(t, "volume", records[0]["kind"])
	require.Equal(t, "/dev/unconfigured", records[0]["device"])
	require.Equal(t, "", records[0]["identity"])
	require.NotContains(t, records[0], "media_id")
	require.Zero(t, records[0]["file_count"])
	require.NotEmpty(t, records[0]["error"])
}

func TestRestoreMediaRecordCoversEveryFailureOfAnOperation(t *testing.T) {
	ctx := context.Background()
	runner, target, _ := setupVolumeRestore(t, "record-failures", map[string][]byte{"file.txt": []byte("saved")})
	t.Cleanup(func() { _ = runner.Close() })
	jobID := runner.job.ID

	// A destination that cannot be validated ends the operation, and the operation is recorded.
	destination := runner.destination
	runner.destination = &entity.RestoreDestination{}
	require.Error(t, runner.restoreMedia(ctx, target))
	runner.destination = destination
	records := readMediaRecords(t, runner.exe, jobID)
	require.Len(t, records, 1)
	require.Contains(t, records[0]["error"], "Restore output root is missing")

	// A failed summary count is recorded as well.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, runner.restoreMedia(canceled, target), context.Canceled)
	records = readMediaRecords(t, runner.exe, jobID)
	require.Len(t, records, 2)
	require.Contains(t, records[1]["error"], "context canceled")

	// A medium that identifies but matches no pending Media records the identity it reported
	// and no Media ID.
	_, other, _ := volumesOf(runner.exe).Add(t, "other-volume", false)
	_, err := (&service{exe: runner.exe}).RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: jobID, Target: readVolumeTarget(runner.exe, other)})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !runner.exe.IsRunning(jobID) }, 5*time.Second, time.Millisecond)
	records = readMediaRecords(t, runner.exe, jobID)
	require.Len(t, records, 3)
	require.Equal(t, other, records[2]["identity"])
	require.NotContains(t, records[2], "media_id")
	require.Contains(t, records[2]["error"], "no frozen pending Restore candidate")

	// Nothing pending starts no operation and records nothing.
	require.NoError(t, runner.db.Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).
		Update("status", entity.CopyStatus_COPY_STATUS_COMPLETED).Error)
	require.NoError(t, runner.restoreMedia(ctx, target))
	require.Len(t, readMediaRecords(t, runner.exe, jobID), 3)
}

// readMediaRecords returns the lines of the Job's media.jsonl, each decoded as a generic object.
func readMediaRecords(t *testing.T, exe *executor.Executor, jobID int64) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(exe.Paths().Work, "jobs", fmt.Sprint(jobID), "media.jsonl"))
	require.NoError(t, err)
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record), string(line))
		records = append(records, record)
	}
	return records
}
