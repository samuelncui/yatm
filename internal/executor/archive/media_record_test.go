package archive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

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

func TestArchiveMediaRecordAppendsOneLinePerOperation(t *testing.T) {
	// A Volume write that fails before the Media is known and a later one that succeeds each append
	// a line to the same Job; the earlier line is never overwritten.
	exe := setupTestExecutor(t, executor.Scripts{})
	_, original, _ := publishArchiveOriginal(t, exe, "original", []byte("content"))
	_, second, _ := publishArchiveOriginal(t, exe, "second", []byte("more"))
	_, identity, _ := volumesOf(exe).Add(t, "spare", false)
	job := createTargetJob(t, exe, nil, original, second)

	// A mismatching expectation fails before any Media record is read: no Media ID, nothing written.
	mismatch := volumeTarget(exe, identity)
	mismatch.Identity = "00000000-0000-0000-0000-000000000000"
	require.Contains(t, writeVolumeTarget(t, exe, job.ID, mismatch).Error, "is not the expected Media")
	records := readMediaRecords(t, exe, job.ID)
	require.Len(t, records, 1)
	failed := records[0]
	require.Equal(t, "archive", failed["operation"])
	require.Equal(t, "volume", failed["kind"])
	require.Equal(t, "append", failed["mode"])
	require.Equal(t, mismatch.Device, failed["device"])
	require.Equal(t, mismatch.Identity, failed["identity"])
	require.NotContains(t, failed, "media_id")
	require.Zero(t, failed["file_count"])
	require.Zero(t, failed["bytes"])
	require.Contains(t, failed["error"], "is not the expected Media")

	// The next operation stores the whole Archive on the Volume and appends its own line.
	target := volumeTarget(exe, identity)
	target.Name = "Spare disk"
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, writeVolumeTarget(t, exe, job.ID, target).Status)
	records = readMediaRecords(t, exe, job.ID)
	require.Len(t, records, 2)
	require.Equal(t, failed, records[0])
	stored, err := exe.Lib().GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_VOLUME, identity)
	require.NoError(t, err)
	require.NotNil(t, stored)
	done := records[1]
	timestamp, ok := done["time"].(string)
	require.True(t, ok)
	_, err = time.Parse(time.RFC3339Nano, timestamp)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(timestamp, "Z"), "time is UTC")
	require.Equal(t, map[string]any{
		"time": timestamp, "operation": "archive", "kind": "volume", "device": target.Device, "identity": identity,
		"name": "Spare disk", "media_id": float64(stored.ID), "mode": "append",
		"file_count": float64(2), "bytes": float64(len("content") + len("more")),
	}, done)
}

func TestArchiveMediaRecordOfADiscBurn(t *testing.T) {
	f := newDiscBurnFixture(t)
	job, files := compressedFixture(t, f.exe)
	written := f.burn(t, job.ID, offCompression(), false)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	media := f.media(t)

	records := readMediaRecords(t, f.exe, job.ID)
	require.Len(t, records, 1)
	var bytes int64
	for _, content := range files {
		bytes += int64(len(content))
	}
	require.Equal(t, "disc", records[0]["kind"])
	require.Equal(t, "format", records[0]["mode"])
	require.Equal(t, f.device, records[0]["device"])
	require.Equal(t, media.Identity, records[0]["identity"])
	require.Equal(t, "Burned", records[0]["name"])
	require.Equal(t, float64(media.ID), records[0]["media_id"])
	require.Equal(t, float64(len(files)), records[0]["file_count"])
	require.Equal(t, float64(bytes), records[0]["bytes"])
	require.NotContains(t, records[0], "error")
}
