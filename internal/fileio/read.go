// Package fileio reads and writes ordinary files for the transfer layer. It opens sources for
// buffered or mapped reads, stages each output in an exclusive temporary file that a rename
// publishes, and captures and restores the native metadata a copy carries. Package signature owns
// the managed signature entry that caches a file's content hash.
package fileio

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// ReadMode selects how a source file's content is read.
type ReadMode uint8

const (
	// ReadBuffered reads through the kernel's buffered path, which is the default.
	ReadBuffered ReadMode = iota
	// ReadMapped reads through a memory mapping.
	ReadMapped
)

func (m ReadMode) String() string {
	switch m {
	case ReadBuffered:
		return "buffered"
	case ReadMapped:
		return "mapped"
	}
	return fmt.Sprintf("unknown(%d)", uint8(m))
}

// Input is one opened source file: the descriptor its metadata and signature entry are read
// through, and the reader that delivers its content. Closing the reader closes the descriptor; a
// mapping is released before it.
type Input struct {
	File   *os.File
	Reader io.ReadCloser
}

// Open opens the single descriptor of one source, with the reader that delivers its content. A
// mapped read sizes its mapping from info, or from the opened descriptor when info is nil, and the
// caller keeps the file stable while it is read. Every other mode reads buffered.
func Open(path string, mode ReadMode, info os.FileInfo) (Input, error) {
	// Only a caller that asks for it reads through a mapping, which retains its descriptor.
	if mode == ReadMapped {
		reader, err := openMapped(path, info)
		if err != nil {
			return Input{}, fmt.Errorf("open src file by mmap fail, %w", err)
		}
		return Input{File: reader.file, Reader: reader}, nil
	}

	// Every other source is read buffered, without updating its access time.
	file, err := openBuffered(path)
	if err != nil {
		return Input{}, fmt.Errorf("open src file fail, %w", err)
	}
	return Input{File: file, Reader: file}, nil
}

// openBuffered opens a source for buffered reading without updating its access time where the
// platform allows it. Linux O_NOATIME needs ownership or privilege, so a refused open falls back
// to an ordinary one; avoiding the access-time update is best effort.
func openBuffered(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|openNoAtime, 0)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return file, err
	}

	return os.Open(path)
}
