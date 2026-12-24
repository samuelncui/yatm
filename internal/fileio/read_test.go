package fileio

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// writeFixture writes one file with the given content and returns its path.
func writeFixture(t *testing.T, name string, content []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write fixture %q: %v", path, err)
	}
	return path
}

func TestOpenBufferedReadsContentAndReportsRefusals(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "source.txt")
	if err := os.WriteFile(path, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}

	file, err := openBuffered(path)
	if err != nil {
		t.Fatalf("openBuffered() error = %v", err)
	}
	content, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close source: %v", err)
	}
	if string(content) != "fixture" {
		t.Fatalf("content = %q, want %q", content, "fixture")
	}

	if _, err := openBuffered(filepath.Join(root, "missing.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("openBuffered(missing) error = %v, want %v", err, os.ErrNotExist)
	}

	// A file this process may not read stays unreadable, so the fallback reports the refusal
	// instead of turning it into a silent success.
	if os.Geteuid() == 0 {
		t.Skip("running as root, which can read a file with no permissions")
	}
	refused := filepath.Join(root, "refused.txt")
	if err := os.WriteFile(refused, []byte("fixture"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := openBuffered(refused); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("openBuffered(refused) error = %v, want %v", err, os.ErrPermission)
	}
}

func TestOpenReadsEveryModeToTheEnd(t *testing.T) {
	for _, mode := range []ReadMode{ReadBuffered, ReadMapped} {
		for _, content := range [][]byte{nil, []byte("mapped reader fixture")} {
			t.Run(mode.String(), func(t *testing.T) {
				path := writeFixture(t, "source.bin", content)
				input, err := Open(path, mode, nil)
				if err != nil {
					t.Fatalf("Open: %v", err)
				}

				// The descriptor stays usable for metadata while the reader owns it.
				info, err := input.File.Stat()
				if err != nil || info.Size() != int64(len(content)) {
					t.Fatalf("Stat through the descriptor = %v / %v", info, err)
				}
				got, err := io.ReadAll(input.Reader)
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("read = %q / %v, want %q", got, err, content)
				}
				if n, err := input.Reader.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatalf("read past the end = (%d, %v), want (0, EOF)", n, err)
				}

				// Closing the reader closes the descriptor.
				if err := input.Reader.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if _, err := input.File.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("Stat after Close = %v, want %v", err, os.ErrClosed)
				}
			})
		}
	}
}

func TestOpenMappedUsesTheGivenSize(t *testing.T) {
	// Indexing already observed the size; a mapped read covers exactly that many bytes.
	content := []byte("indexed mapping fixture")
	path := writeFixture(t, "indexed.bin", content)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	input, err := Open(path, ReadMapped, info)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer input.Reader.Close()
	got, err := io.ReadAll(input.Reader)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("read = %q / %v, want %q", got, err, content)
	}

	// A mapped open of a missing file fails without a reader.
	if _, err := Open(filepath.Join(t.TempDir(), "missing.bin"), ReadMapped, nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open(missing) error = %v, want %v", err, os.ErrNotExist)
	}
}

func TestMappedCloseIsIdempotent(t *testing.T) {
	input, err := Open(writeFixture(t, "close.bin", []byte("fixture")), ReadMapped, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := input.Reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := input.Reader.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if n, err := input.Reader.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("read after Close = (%d, %v), want (0, EOF)", n, err)
	}
}
