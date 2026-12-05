package executor

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// SameMount checks the native mount identity without following a leaf symlink.
func SameMount(root, filename string) (bool, error) {
	// Device numbers alone cannot distinguish a bind mount of the same filesystem.
	var rootStat, fileStat unix.Statx_t
	flags := unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if err := unix.Statx(unix.AT_FDCWD, root, flags, unix.STATX_MNT_ID, &rootStat); err != nil {
		return false, err
	}
	if err := unix.Statx(unix.AT_FDCWD, filename, flags, unix.STATX_MNT_ID, &fileStat); err != nil {
		return false, err
	}
	if rootStat.Mask&unix.STATX_MNT_ID == 0 || fileStat.Mask&unix.STATX_MNT_ID == 0 {
		return false, fmt.Errorf("filesystem operation requires kernel mount identity support")
	}
	return rootStat.Mnt_id == fileStat.Mnt_id, nil
}

// MountedBelow reports whether a filesystem, a bind mount included, is mounted strictly inside dir.
// It reads the mount table once instead of examining every descendant.
func MountedBelow(dir string) (bool, error) {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	return mountedBelow(string(table), dir), nil
}

// mountedBelow searches mountinfo text, whose fifth field is the mount point with space, tab,
// newline and backslash written as three-digit octal escapes.
func mountedBelow(table, dir string) bool {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, line := range strings.Split(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && strings.HasPrefix(unescapeMountPoint(fields[4]), prefix) {
			return true
		}
	}
	return false
}

func unescapeMountPoint(value string) string {
	var result strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] == '\\' && index+3 < len(value) {
			if code, err := strconv.ParseUint(value[index+1:index+4], 8, 8); err == nil {
				result.WriteByte(byte(code))
				index += 3
				continue
			}
		}
		result.WriteByte(value[index])
	}
	return result.String()
}
