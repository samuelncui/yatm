//go:build unix

package transfer

import (
	"io/fs"
	"syscall"
)

// fileDevice returns the filesystem device that info was observed on.
func fileDevice(info fs.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

// statDevice returns the filesystem device of an existing path, following symlinks.
func statDevice(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	return uint64(st.Dev), nil
}
