//go:build darwin || linux

package fileio

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"syscall"

	"github.com/samuelncui/yatm/internal/usertext"
)

// munmap is a variable so a test can count the mappings a failed open releases.
var munmap = syscall.Munmap

// mappedReader reads one file sequentially through a read-only shared mapping. It owns the
// mapping and the descriptor the mapping was created from.
type mappedReader struct {
	file  *os.File
	data  []byte
	index int
}

// openMapped opens filename and maps the size info reports, or the size of the opened
// descriptor when info is nil.
func openMapped(filename string, info os.FileInfo) (*mappedReader, error) {
	// Retain descriptor ownership until the mapping has been acquired successfully.
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	if info == nil {
		info, err = file.Stat()
		if err != nil {
			return nil, err
		}
	}

	// Reject lengths that cannot be represented by a mapping on this platform.
	size := info.Size()
	if size < 0 {
		return nil, fmt.Errorf("mmap: file %q has negative size", filename)
	}
	if size != int64(int(size)) {
		return nil, fmt.Errorf("mmap: file %q is too large", filename)
	}

	// An empty file has no mapping, but it still has the descriptor this reader owns.
	var data []byte
	if size != 0 {
		data, err = syscall.Mmap(int(file.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return nil, fmt.Errorf("create mmap fail, %q, %w", file.Name(), err)
		}
		// The mapping is not reachable through a reader yet, so this error path releases it.
		if err := prefetch(data); err != nil {
			_ = munmap(data)
			return nil, fmt.Errorf("madvise fail, %q, %w", file.Name(), err)
		}
	}

	// Transfer both resources to the reader; Close owns their release.
	reader := &mappedReader{file: file, data: data}
	file = nil
	return reader, nil
}

// Read implements io.Reader. The end of the mapped content is io.EOF, also alongside the last
// bytes of a short read, and a closed reader is at its end. A page the kernel cannot read is an error, and
// so is the end of a file whose size is no longer the mapped one.
func (r *mappedReader) Read(buf []byte) (int, error) {
	if r.index >= len(r.data) {
		return 0, r.end()
	}
	n, err := copyMapped(buf, r.data[r.index:])
	if err != nil {
		// A page beyond the present end of the file is missing for that reason.
		if changed := r.end(); changed != io.EOF {
			return 0, changed
		}
		return 0, &os.PathError{Op: "read", Path: r.file.Name(), Err: err}
	}
	r.index += n
	if n < len(buf) {
		return n, r.end()
	}
	return n, nil
}

// end returns io.EOF, or why the mapped content is not that of the file: a mapping keeps its size, and holds
// zeros after the end of a file that has become shorter.
func (r *mappedReader) end() error {
	if r.file == nil {
		return io.EOF
	}
	info, err := r.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() != int64(len(r.data)) {
		return usertext.With(fmt.Errorf("file changed its size while it was mapped, path=%q mapped=%d size=%d", r.file.Name(), len(r.data), info.Size()), "The file %q changed its size during the read. Stop programs that write it.", r.file.Name())
	}
	return io.EOF
}

// copyMapped copies out of a mapping. The kernel reads its pages only now, and raises a fault for one it
// cannot give, because its disk failed or the file has become shorter. A fault that nothing recovers ends the
// whole process; here it is the EIO that an ordinary read of a failed disk returns.
func copyMapped(dst, src []byte) (n int, err error) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		// Copying between two slices has no other way to panic.
		if recover() != nil {
			n, err = 0, syscall.EIO
		}
	}()
	return copy(dst, src), nil
}

// Close releases the mapping and then the descriptor. It is idempotent: a second call releases
// nothing, and an empty mapping still closes the descriptor it retains.
func (r *mappedReader) Close() error {
	// Detach owned resources so another Close has nothing left to release.
	data, file := r.data, r.file
	r.data, r.file = nil, nil

	// Unmap before closing the descriptor, retaining errors from both operations.
	var unmapErr error
	if len(data) != 0 {
		unmapErr = syscall.Munmap(data)
	}
	if file == nil {
		return unmapErr
	}
	return errors.Join(unmapErr, file.Close())
}
