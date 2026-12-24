package fileio

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPreallocateGoesOnAfterASignal(t *testing.T) {
	// tmpfs is one of the filesystems whose fallocate a signal interrupts.
	const root, tmpfs = "/dev/shm", 0x01021994
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root, &stat); err != nil || stat.Type != tmpfs {
		t.Skip("no tmpfs at " + root)
	}
	directory, err := os.MkdirTemp(root, "yatm-preallocate-")
	require.NoError(t, err)
	defer os.RemoveAll(directory)

	// The runtime ignores a SIGURG that is not its own.
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_ = syscall.Kill(os.Getpid(), syscall.SIGURG)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()

	const size = 8 << 20
	for range 200 {
		file, err := os.Create(filepath.Join(directory, "target"))
		require.NoError(t, err)
		require.NoError(t, Preallocate(file, size))
		info, err := file.Stat()
		require.NoError(t, err)
		require.EqualValues(t, size, info.Size())
		require.NoError(t, file.Close())
	}
}

func TestPreallocateReservesOnlyWhereTheFilesystemCan(t *testing.T) {
	previous := fallocate
	t.Cleanup(func() { fallocate = previous })
	file, err := os.Create(filepath.Join(t.TempDir(), "target"))
	require.NoError(t, err)
	defer file.Close()

	// A filesystem without fallocate reserves nothing; every other refusal is the caller's.
	for answer, want := range map[syscall.Errno]error{
		syscall.EOPNOTSUPP: nil, syscall.ENOSYS: nil, syscall.ENOSPC: syscall.ENOSPC, syscall.EIO: syscall.EIO,
	} {
		calls := 0
		fallocate = func(int, uint32, int64, int64) error {
			calls++
			return answer
		}
		require.Equal(t, want, Preallocate(file, 1), "%v", answer)
		require.Equal(t, 1, calls)
	}
}

func TestSetMetadataKeepsWhatAnOwnerChangeClears(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root gives a file another owner")
	}
	// Linux clears the setuid and setgid bits and the capabilities of an executable when its owner changes.
	filename := filepath.Join(t.TempDir(), "program")
	require.NoError(t, os.WriteFile(filename, []byte("program"), 0o600))
	mode := os.ModeSetuid | os.ModeSetgid | 0o755
	capability := Xattr{Name: "security.capability", Value: append([]byte{1, 0, 0, 2, 0, 4}, make([]byte, 14)...)}
	require.NoError(t, SetMetadata(filename, mode, time.Unix(1, 0),
		Attributes{Owner: &Owner{UID: 1234, GID: 1234}, Xattrs: []Xattr{capability}}))

	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, mode, info.Mode())
	attrs, err := ReadAttributes(filename, info, false)
	require.NoError(t, err)
	require.Equal(t, &Owner{UID: 1234, GID: 1234}, attrs.Owner)
	require.Equal(t, []Xattr{capability}, attrs.Xattrs)
	require.True(t, info.ModTime().Equal(time.Unix(1, 0)))
}
