package restore

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

const programMode = fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky | 0o751

// leftOutPaths counts the log lines that name an output without a setuid or setgid bit of its version.
func leftOutPaths(hook *logtest.Hook) int {
	count := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level == logrus.InfoLevel && strings.HasPrefix(entry.Message, "restore left out the setuid or setgid bit") {
			count++
		}
	}
	return count
}

// TestRestoreWithoutAnOwnerLeavesOutSetuidAndSetgid restores a program from a source that records no owner, as a
// tar member does. A later operation trusts the staged output as it is, without the bits.
func TestRestoreWithoutAnOwnerLeavesOutSetuidAndSetgid(t *testing.T) {
	// The member carries the whole mode of the saved version.
	ctx := context.Background()
	content := []byte("saved program")
	runner, _, candidates := setupVolumeRestoreMode(t, "no-owner", map[string][]byte{"program": content}, programMode)
	candidate := candidates[0]
	logger, hook := logtest.NewNullLogger()
	runner.logger = logger
	metadataPath := filepath.Join(t.TempDir(), "metadata")
	require.NoError(t, os.WriteFile(metadataPath, content, 0o600))
	require.NoError(t, os.Chmod(metadataPath, programMode))
	info, err := os.Stat(metadataPath)
	require.NoError(t, err)
	session := &endpointReadSession{source: &restoreContentSource{content: content, info: info}}

	buffer := startTestBuffer(t, runner)
	items := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: candidate.MediaID, session: session, batch: 1}
	engine, err := transfer.NewStream(ctx, buffer.onResults, transfer.WithHashPolicy(transfer.HashReadRefresh),
		transfer.Overwrite(true), transfer.SetFromDevice(mediapkg.DeviceOptions(session.Capabilities().Read)...))
	require.NoError(t, err)
	require.NoError(t, errors.Join(items.consume(ctx, engine), buffer.Close()))

	target := runner.restoreTarget(candidate.TargetPath)
	staged, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, fs.ModeSticky|0o751, staged.Mode())
	require.Equal(t, candidate.MtimeNS, staged.ModTime().UnixNano())

	// Other bytes of the same size and mtime tell whether the next operation reads the output.
	require.NoError(t, os.WriteFile(target, make([]byte, len(content)), 0o600))
	require.NoError(t, os.Chtimes(target, staged.ModTime(), staged.ModTime()))
	require.NoError(t, runner.checkStaged(ctx, candidate.MediaID))
	require.NoError(t, runner.finalizeOutputs(ctx, candidate.MediaID))

	var output File
	require.NoError(t, runner.db.First(&output, candidate.ItemID).Error)
	require.True(t, output.ResultCompleted, "the unchanged output is published without its content being read")
	published, err := os.Stat(target)
	require.NoError(t, err)
	require.Equal(t, fs.ModeSticky|0o751, published.Mode())
	require.Equal(t, 1, leftOutPaths(hook))

	// The original has the mode the file has, and the version keeps its own.
	original, err := readOriginal(ctx, runner.exe.Lib(), candidate.FileID)
	require.NoError(t, err)
	require.Equal(t, fs.ModeSticky|0o751, fs.FileMode(original.Mode))
	version, err := runner.exe.Lib().GetFileVersion(ctx, candidate.FileVersionID)
	require.NoError(t, err)
	require.Equal(t, programMode, fs.FileMode(version.Mode))
}

// TestRestoreFromVolumeKeepsSetuidWithItsOwner restores a program that the Volume holds with its owner.
func TestRestoreFromVolumeKeepsSetuidWithItsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root gives a file another owner")
	}
	runner, target, candidates := setupVolumeRestoreMode(t, "owner", map[string][]byte{"program": []byte("saved")}, programMode,
		func(filename string) {
			require.NoError(t, os.Chown(filename, 1234, 1234))
			require.NoError(t, os.Chmod(filename, programMode))
		})
	candidate := candidates[0]
	logger, hook := logtest.NewNullLogger()
	runner.logger = logger

	job := runRestore(t, runner, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)

	info, err := os.Stat(runner.restoreTarget(candidate.TargetPath))
	require.NoError(t, err)
	require.Equal(t, programMode, info.Mode())
	require.EqualValues(t, 1234, info.Sys().(*syscall.Stat_t).Uid)
	require.EqualValues(t, 1234, info.Sys().(*syscall.Stat_t).Gid)
	require.Zero(t, leftOutPaths(hook))
}

// TestRestoreAdoptedOutputGetsNoSetuidItLacks adopts an existing output of equal content, which keeps the bits
// it has and gets none.
func TestRestoreAdoptedOutputGetsNoSetuidItLacks(t *testing.T) {
	for _, fixture := range []struct {
		name            string
		existing, after fs.FileMode
		leftOut         int
	}{
		{name: "without", existing: 0o600, after: fs.ModeSticky | 0o751, leftOut: 1},
		{name: "with", existing: fs.ModeSetuid | fs.ModeSetgid | 0o700, after: programMode},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			content := []byte("saved")
			runner, target, candidates := setupVolumeRestoreMode(t, "adopted", map[string][]byte{"program": content}, programMode)
			candidate := candidates[0]
			logger, hook := logtest.NewNullLogger()
			runner.logger = logger
			filename := runner.restoreTarget(candidate.TargetPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
			require.NoError(t, os.WriteFile(filename, content, 0o600))
			require.NoError(t, os.Chmod(filename, fixture.existing))
			require.NoError(t, os.Chtimes(filename, time.Unix(40, 0), time.Unix(40, 0)))

			job := runRestore(t, runner, target)
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)

			info, err := os.Stat(filename)
			require.NoError(t, err)
			require.Equal(t, fixture.after, info.Mode())
			require.Equal(t, fixture.leftOut, leftOutPaths(hook))
		})
	}
}
