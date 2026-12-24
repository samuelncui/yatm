//go:build linux

package transfer

import (
	"errors"
	"os"
	"syscall"
)

// openDirect opens path with O_DIRECT so its I/O bypasses the page cache. Where the filesystem refuses
// O_DIRECT it opens normally and reports false.
func openDirect(path string, flag int) (*os.File, bool, error) {
	file, err := os.OpenFile(path, flag|syscall.O_DIRECT, 0o644)
	if err == nil {
		return file, true, nil
	}
	if !errors.Is(err, syscall.EINVAL) {
		return nil, false, err
	}
	file, err = os.OpenFile(path, flag, 0o644)
	return file, false, err
}
