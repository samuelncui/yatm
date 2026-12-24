package fileio

import (
	"errors"
	"os"
	"syscall"

	"github.com/samuelncui/yatm/internal/fileio/signature"
)

// fallocate is a variable so a test can answer for a filesystem.
var fallocate = syscall.Fallocate

// Preallocate reserves size bytes for a random output where its filesystem can. One without fallocate, such as
// NFSv3 or many a FUSE filesystem, reserves nothing, and a lack of space shows once the output is written.
func Preallocate(file *os.File, size int64) error {
	for {
		err := fallocate(int(file.Fd()), 0, 0, size)
		if errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) {
			return nil
		}
		// Some filesystems stop at any signal, and the Go runtime sends its threads signals of its own.
		if err != syscall.EINTR {
			return err
		}
	}
}

// OrdinaryXattr reports whether an extended attribute is copied with a file; the managed signature
// entry never is.
func OrdinaryXattr(name string) bool {
	return !signature.IsAttribute(name)
}
