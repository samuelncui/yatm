//go:build linux

package transfer

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// NewGrouper returns the Grouper of this machine: a device that sysfs resolves groups by its whole disks,
// anything else by its mount point.
func NewGrouper() *Grouper {
	sys := linuxSystem{sysRoot: "/sys", mountinfo: "/proc/self/mountinfo"}
	return newGrouper(statDevice, func(path string, dev uint64) (Group, error) {
		// The mount point fallback compares the path as the mount table lists it, with symlinks resolved.
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			return Group{}, err
		}
		return sys.group(realPath, unix.Major(dev), unix.Minor(dev))
	})
}
