package archive_test

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// evictFile drops a file's content from the page cache, once it is on the disk.
func evictFile(filename string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED), file.Close())
}
