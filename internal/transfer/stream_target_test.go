package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/fileio"
)

// watchedReader reports its first read and how many files are read at once, and may fail.
type watchedReader struct {
	io.ReadCloser
	once   sync.Once
	start  func()
	active *atomic.Int32
	most   *atomic.Int32
	err    error
}

func (r *watchedReader) Read(p []byte) (int, error) {
	r.once.Do(r.start)
	defer r.active.Add(-1)
	if n := r.active.Add(1); n > r.most.Load() {
		r.most.Store(n)
	}
	if r.err != nil {
		return 0, r.err
	}
	time.Sleep(100 * time.Microsecond)
	return r.ReadCloser.Read(p)
}

// TestStreamTargetReadsNativeSourcesAhead keeps the stream at its first member until later files have been
// read, a few at once and in their order, and still gets the members one after another.
func TestStreamTargetReadsNativeSourcesAhead(t *testing.T) {
	const count, bad, threads = 40, 17, 4
	root := t.TempDir()
	var want [][]byte
	for index := range count {
		data := bytes.Repeat([]byte{byte(index)}, 1000+index)
		want = append(want, data)
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("%02d", index)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Count the files whose content has been asked for.
	var lock sync.Mutex
	var active, most atomic.Int32
	var started []string
	ahead := make(chan struct{})
	readError := errors.New("bad sector")
	open := func(path string, mode ReadMode, info os.FileInfo) (fileio.Input, error) {
		input, err := fileio.Open(path, mode, info)
		if err != nil {
			return input, err
		}
		reader := &watchedReader{ReadCloser: input.Reader, active: &active, most: &most, start: func() {
			lock.Lock()
			defer lock.Unlock()
			if started = append(started, filepath.Base(path)); len(started) == count/2 {
				close(ahead)
			}
		}}
		if filepath.Base(path) == fmt.Sprintf("%02d", bad) {
			reader.err = readError
		}
		input.Reader = reader
		return input, nil
	}

	// The target takes one member at a time.
	var order []int
	got, member := make([][]byte, count), -1
	target := func(index int) ContentTarget {
		return testContentTarget(func(context.Context, ContentMetadata) (ContentWriter, error) {
			if member != -1 {
				return nil, fmt.Errorf("member %d opens while member %d is open", index, member)
			}
			member = index
			order = append(order, index)
			if index == 0 {
				select {
				case <-ahead:
				case <-time.After(10 * time.Second):
					return nil, errors.New("no file is read ahead of the stream")
				}
			}
			return &testContentWriter{Writer: (*appendWriter)(&got[index]), finish: func(cause error) error {
				member = -1
				if cause != nil {
					return fmt.Errorf("%w, %w", ErrMemberSettled, cause)
				}
				return nil
			}}, nil
		})
	}
	var results []Result
	engine, err := NewStream(t.Context(), func(batch []Result) error { results = append(results, batch...); return nil },
		WithHashPolicy(HashRead), SetFromDevice(DeviceThreads(threads)), SetToDevice(LinearDevice(true)), withFS(fsHooks{open: open}))
	if err != nil {
		t.Fatal(err)
	}
	for index := range count {
		item := &testContentItem{SimpleJob: &SimpleJob{Path: filepath.Join(root, fmt.Sprintf("%02d", index)), Dsts: []string{fmt.Sprint(index)}},
			targets: []ContentTarget{target(index)}}
		if err := engine.Submit(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	// No more files are read at once than the source device takes, and none long before its turn.
	if most.Load() > threads {
		t.Fatalf("%d files are read at once, want at most %d", most.Load(), threads)
	}
	for index, name := range started {
		if place, _ := strconv.Atoi(name); place > index+threads {
			t.Fatalf("file %s is read as number %d", name, index)
		}
	}

	// Only the file that cannot be read fails.
	if !slices.IsSorted(order) || len(order) != count || len(results) != count {
		t.Fatalf("members came as %v with %d results", order, len(results))
	}
	for index := range count {
		if index != bad && !bytes.Equal(got[index], want[index]) {
			t.Fatalf("member %d has %d bytes, want %d", index, len(got[index]), len(want[index]))
		}
	}
	failed := 0
	for _, result := range results {
		if result.Err != nil || result.Targets[0].Err != nil {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("%d files failed, want 1", failed)
	}
}

// appendWriter keeps what is written.
type appendWriter []byte

func (w *appendWriter) Write(p []byte) (int, error) {
	*w = append(*w, p...)
	return len(p), nil
}
