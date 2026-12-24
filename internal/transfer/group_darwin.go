//go:build darwin

package transfer

import (
	"io/fs"

	"golang.org/x/sys/unix"
)

// NewGrouper returns the Grouper of this machine: a local disk, an APFS container included, groups by
// its whole disk, anything else by its mount point.
func NewGrouper() *Grouper {
	return newGrouper(statDevice, func(path string, _ uint64) (Group, error) {
		var st unix.Statfs_t
		if err := unix.Statfs(path, &st); err != nil {
			return Group{}, &fs.PathError{Op: "statfs", Path: path, Err: err}
		}
		return darwinGroup(darwinMount{
			from:   unix.ByteSliceToString(st.Mntfromname[:]),
			fstype: unix.ByteSliceToString(st.Fstypename[:]),
			on:     unix.ByteSliceToString(st.Mntonname[:]),
		}), nil
	})
}
