package fileio

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Writeback writes a range that was just written to the disk and waits for it, so that the kernel does
// not write it at some later moment. It neither commits metadata nor makes the range durable; a
// filesystem that cannot do it leaves the range to the kernel.
func Writeback(file *os.File, offset, size int64) error {
	err := unix.SyncFileRange(int(file.Fd()), offset, size,
		unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ESPIPE) || errors.Is(err, unix.EINVAL) {
		return nil
	}
	if err != nil {
		return &os.PathError{Op: "sync_file_range", Path: file.Name(), Err: err}
	}
	return nil
}
