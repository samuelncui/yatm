package device

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// envScript writes a script that saves the environment it receives in dir under its name, then runs rest.
func envScript(t *testing.T, dir, name, rest string) string {
	t.Helper()
	return writeTestScript(t, name, "env > '"+filepath.Join(dir, name)+"'\n"+rest)
}

// scriptInputs reads the environment a script saved.
func scriptInputs(t *testing.T, dir, name string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	inputs := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		key, value, _ := strings.Cut(line, "=")
		inputs[key] = value
	}
	return inputs
}

// requireInputs checks that a script received want and none of the names absent.
func requireInputs(t *testing.T, inputs, want map[string]string, absent ...string) {
	t.Helper()
	for key, value := range want {
		require.Contains(t, inputs, key)
		require.Equal(t, value, inputs[key], key)
	}
	for _, key := range absent {
		require.NotContains(t, inputs, key)
	}
}

func quietLogger() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

// The pre-stable Disc and Volume input names; no script receives them.
var removedInputs = []string{"DISC_FS", "VOLUME_FS", "VOLUME_LABEL", "VOLUME_ID", "VOLUME_UUID"}

func TestTapeScriptsReceiveTheCommonInputsAndTheTapeNames(t *testing.T) {
	ctx := context.Background()
	saved := t.TempDir()
	queue := NewQueue()
	tapes := NewTapes(queue, nil, TapeScripts{
		Encrypt: envScript(t, saved, "encrypt", ""), Mkfs: envScript(t, saved, "format", ""),
		Mount: envScript(t, saved, "mount", ""), Umount: envScript(t, saved, "umount", ""),
	}, t.TempDir())
	handle := tapes.Open(queue.NewLeases(), "/dev/nst0", quietLogger())
	tapeDir := filepath.Join(t.TempDir(), "ABC001")
	require.NoError(t, handle.Encrypt(ctx, "/run/key", "ABC001", "Tape * name", tapeDir))
	require.NoError(t, handle.Format(ctx, "ABC001", "Tape * name", tapeDir))
	mountPoint, err := handle.Mount(ctx, tapeDir)
	require.NoError(t, err)
	require.NoError(t, handle.Unmount(ctx, mountPoint, tapeDir))

	// Every common name a Tape script receives comes with its v0.1.x Tape name, with the same value.
	identity := map[string]string{
		"DEVICE": "/dev/nst0", "MEDIA_IDENTITY": "ABC001", "MEDIA_NAME": "Tape * name", "WORK_DIR": tapeDir,
		"TAPE_BARCODE": "ABC001", "TAPE_NAME": "Tape * name", "TAPE_DIR": tapeDir,
	}
	encrypt := map[string]string{"KEY_FILE": "/run/key"}
	for key, value := range identity {
		encrypt[key] = value
	}
	requireInputs(t, scriptInputs(t, saved, "encrypt"), encrypt, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "format"), identity, removedInputs...)
	mounted := map[string]string{"DEVICE": "/dev/nst0", "MOUNT_POINT": mountPoint, "WORK_DIR": tapeDir, "TAPE_DIR": tapeDir}
	requireInputs(t, scriptInputs(t, saved, "mount"), mounted, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "umount"), mounted, removedInputs...)
}

func TestDiscScriptsReceiveTheCommonInputs(t *testing.T) {
	ctx := context.Background()
	saved := t.TempDir()
	queue := NewQueue()
	discs := NewDiscs(queue, []string{"/dev/sr0"}, DiscScripts{
		Mount: envScript(t, saved, "mount", ""), Umount: envScript(t, saved, "umount", ""), Burn: envScript(t, saved, "burn", ""),
	}, t.TempDir())
	handle := discs.Open(queue.NewLeases(), "/dev/sr0", quietLogger())
	mountPoint, err := handle.Mount(ctx, "iso9660")
	require.NoError(t, err)
	require.NoError(t, handle.Unmount(ctx, mountPoint))
	staging := t.TempDir()
	at := time.Date(2024, 3, 4, 5, 6, 7, 80_000_000, time.UTC)
	require.NoError(t, handle.Burn(ctx, staging, []disc.PathListEntry{{DiscPath: "a.txt", Source: "/src/a.txt"}}, "Family 2024", at))

	// MEDIA_IDENTITY is the filesystem UUID the burned disc is to report, as Linux reports it.
	requireInputs(t, scriptInputs(t, saved, "mount"),
		map[string]string{"DEVICE": "/dev/sr0", "MOUNT_POINT": mountPoint, "MEDIA_FORMAT": "iso9660"}, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "umount"), map[string]string{"DEVICE": "/dev/sr0", "MOUNT_POINT": mountPoint}, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "burn"), map[string]string{
		"DEVICE": "/dev/sr0", "FILE_LIST": filepath.Join(staging, "path-list"), "MEDIA_NAME": "Family 2024",
		"MEDIA_IDENTITY": "2024-03-04-05-06-07-08",
	}, removedInputs...)
}

func TestVolumeScriptsReceiveTheCommonInputs(t *testing.T) {
	ctx := context.Background()
	saved := t.TempDir()
	queue := NewQueue()
	leases := queue.NewLeases()
	t.Cleanup(leases.Release)
	group := ScriptGroup{
		Name: "ext4", Types: []string{"HDD"},
		Mount: envScript(t, saved, "mount", ""), Umount: envScript(t, saved, "umount", ""), Format: envScript(t, saved, "format", ""),
	}
	info := writeTestScript(t, "info", `printf '{"identity":"`+testIdentity+`","format":"ext4","type":"HDD"}' > "$OUT"`)
	disks := NewHardDisks(queue, HardDiskScripts{Info: info, Groups: []ScriptGroup{group}}, t.TempDir())
	identified := &Identification{
		Identity: testIdentity, Format: "ext4", Type: "HDD",
		Disk: &disk.Disk{Device: testDisk, State: disk.Usable}, DiskKey: hardDiskKey(testDisk),
	}
	hard, err := disks.Open(leases, identified, testDisk, "", true, quietLogger())
	require.NoError(t, err)
	_, err = hard.Format(ctx, "Archive 01")
	require.NoError(t, err)
	mountPoint, err := disks.mountPoint(testIdentity)
	require.NoError(t, err)
	_, err = hard.Mount(ctx)
	require.NoError(t, err)
	require.NoError(t, hard.Unmount(ctx))

	requireInputs(t, scriptInputs(t, saved, "format"), map[string]string{"DEVICE": testDisk, "MEDIA_NAME": "Archive 01"}, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "mount"),
		map[string]string{"DEVICE": testDisk, "MOUNT_POINT": mountPoint, "MEDIA_FORMAT": "ext4"}, removedInputs...)
	requireInputs(t, scriptInputs(t, saved, "umount"), map[string]string{"DEVICE": testDisk, "MOUNT_POINT": mountPoint}, removedInputs...)
}
