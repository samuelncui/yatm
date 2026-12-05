//go:build darwin || freebsd

package executor

import (
	"strings"

	"golang.org/x/sys/unix"
)

// SameMount checks the native mount identity without following a leaf symlink.
func SameMount(root, filename string) (bool, error) {
	// Compare actual mount roots, not merely the device containing the objects.
	var rootStat, fileStat unix.Statfs_t
	if err := unix.Statfs(root, &rootStat); err != nil {
		return false, err
	}
	if err := unix.Statfs(filename, &fileStat); err != nil {
		return false, err
	}
	return rootStat.Fsid == fileStat.Fsid && rootStat.Mntonname == fileStat.Mntonname, nil
}

// MountedBelow reports whether a filesystem is mounted strictly inside dir. It reads the mount table
// once instead of examining every descendant.
func MountedBelow(dir string) (bool, error) {
	count, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return false, err
	}
	mounts := make([]unix.Statfs_t, count)
	if count, err = unix.Getfsstat(mounts, unix.MNT_NOWAIT); err != nil {
		return false, err
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, mount := range mounts[:count] {
		if strings.HasPrefix(unix.ByteSliceToString(mount.Mntonname[:]), prefix) {
			return true, nil
		}
	}
	return false, nil
}
