//go:build darwin || linux

package fileio

import (
	"bytes"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
)

func TestMappedReadOfAMissingPageIsAnError(t *testing.T) {
	// The kernel raises a fault for a mapped page that lies beyond the end of its file now, as it does for one
	// that the disk cannot read. That read fails, and the process goes on.
	page := os.Getpagesize()
	content := bytes.Repeat([]byte("mapped"), page)
	path := writeFixture(t, "truncated.bin", content)
	reader, err := openMapped(path, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer reader.Close()
	if err := os.Truncate(path, int64(page)); err != nil {
		t.Fatal(err)
	}

	// What the file still holds is read. The page after it is an I/O error, which the reader explains by the
	// size of the file.
	got := make([]byte, page)
	if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, content[:page]) {
		t.Fatalf("read of the first page = %v, want its content", err)
	}
	if n, err := copyMapped(got, reader.data[page:]); n != 0 || !errors.Is(err, syscall.EIO) {
		t.Fatalf("copy of a missing page = (%d, %v), want %v", n, err, syscall.EIO)
	}
	if n, err := reader.Read(got); n != 0 || err == nil || err == io.EOF {
		t.Fatalf("read of a missing page = (%d, %v), want a failure", n, err)
	}
}

func TestMappedReadEndsAtTheSizeOfTheFile(t *testing.T) {
	// A mapping keeps the size it was made with. A file that became shorter within its last page reads as
	// zeros there, and one that grew reads as its beginning, so either is a failure at the end.
	content := []byte("mapped content")
	for name, size := range map[string]int64{"shorter": 6, "longer": 20} {
		t.Run(name, func(t *testing.T) {
			path := writeFixture(t, "changed.bin", content)
			reader, err := openMapped(path, nil)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer reader.Close()
			if err := os.Truncate(path, size); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadAll(reader); err == nil {
				t.Fatal("the mapping of a file of another size read to a plain end")
			}
		})
	}
}
