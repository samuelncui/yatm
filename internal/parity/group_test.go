package parity

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"testing"
)

// shortReader claims a size larger than the bytes it can read.
type shortReader struct{ *bytes.Reader }

func (r shortReader) Size() int64 { return r.Reader.Size() + 1 }

func TestEncodeGroupWindows(t *testing.T) {
	rng := rand.New(rand.NewPCG(6, 0))
	for _, c := range [][2]int{{4, 2}, {6, 3}, {1, 1}, {8, 3}} {
		k, m := c[0], c[1]
		t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
			coder := newTestCoder(t, k, m)

			// Data positions of mixed valid lengths, some absent; the longest sets the parity length.
			lengths := []int{1000, -1, 777, 1000, 3, 0, 999, -1}
			data := make([][]byte, k)
			sources := make([]ShardReader, k)
			size := 0
			for q := range data {
				l := lengths[(q+k-1)%len(lengths)]
				if l < 0 {
					continue
				}
				data[q] = randomBytes(rng, l)
				sources[q] = bytes.NewReader(data[q])
				size = max(size, l)
			}

			// Encode the whole group in one buffer as the reference.
			want := make([][]byte, m)
			for r := range want {
				want[r] = make([]byte, size)
			}
			if err := coder.Encode(data, want); err != nil {
				t.Fatalf("Encode failed: %v", err)
			}

			for _, window := range []int{1, 7, 64, 333, 500, size, size + 5} {
				sinks := make([]io.Writer, m)
				for r := range sinks {
					sinks[r] = new(bytes.Buffer)
				}
				n, err := coder.EncodeGroup(context.Background(), sources, sinks, window)
				if err != nil {
					t.Fatalf("EncodeGroup with window %d failed: %v", window, err)
				}
				if n != int64(size) {
					t.Fatalf("EncodeGroup with window %d returned %d bytes, want %d", window, n, size)
				}
				for r, sink := range sinks {
					if !bytes.Equal(sink.(*bytes.Buffer).Bytes(), want[r]) {
						t.Fatalf("window %d: parity index %d differs from the whole-buffer encoding", window, r+1)
					}
				}
			}
		})
	}
}

func TestEncodeGroupErrors(t *testing.T) {
	coder := newTestCoder(t, 2, 1)
	ctx := context.Background()
	sinks := []io.Writer{io.Discard}
	full := bytes.NewReader(make([]byte, 100))

	// A group without data writes nothing.
	n, err := coder.EncodeGroup(ctx, []ShardReader{nil, nil}, sinks, 16)
	if n != 0 || err != nil {
		t.Fatalf("EncodeGroup without data returned %d, %v", n, err)
	}

	// Cancellation stops before the next read.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := coder.EncodeGroup(canceled, []ShardReader{full, nil}, sinks, 16); !errors.Is(err, context.Canceled) {
		t.Fatalf("EncodeGroup after cancel returned %v", err)
	}

	// A source shorter than its size fails instead of counting as zeros.
	short := shortReader{bytes.NewReader(make([]byte, 50))}
	if _, err := coder.EncodeGroup(ctx, []ShardReader{full, short}, sinks, 16); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("EncodeGroup with a short source returned %v", err)
	}

	// The shard counts must match the code.
	if _, err := coder.EncodeGroup(ctx, []ShardReader{full}, sinks, 16); err == nil {
		t.Fatal("EncodeGroup accepted one data shard for k=2")
	}
}

// gate is a parity shard whose first write waits until it is opened.
type gate struct {
	bytes.Buffer
	opened chan struct{}
	err    error
}

func (g *gate) Write(p []byte) (int, error) {
	<-g.opened
	if g.err != nil {
		return 0, g.err
	}
	return g.Buffer.Write(p)
}

// notedReader reports reads from an offset on.
type notedReader struct {
	ShardReader
	from int64
	read chan struct{}
	once sync.Once
}

func (r *notedReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.from {
		r.once.Do(func() { close(r.read) })
	}
	return r.ShardReader.ReadAt(p, off)
}

func TestEncodeGroupReadsWhileItWrites(t *testing.T) {
	coder, err := NewCoder(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	const window = 100
	data := bytes.Repeat([]byte("0123456789"), 50)
	encode := func(failure error) (*gate, error) {
		// The first window of parity is written only after the second one of data has been read.
		source := &notedReader{ShardReader: bytes.NewReader(data), from: window, read: make(chan struct{})}
		sink := &gate{opened: source.read, err: failure}
		_, err := coder.EncodeGroup(t.Context(), []ShardReader{source}, []io.Writer{sink}, window)
		return sink, err
	}
	sink, err := encode(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]byte{make([]byte, len(data))}
	if err := coder.Encode([][]byte{data}, want); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sink.Bytes(), want[0]) {
		t.Fatal("parity differs from encoding at once")
	}

	// A failed write ends the encoding, and no later window is written behind the hole.
	failure := errors.New("disk failed")
	if sink, err = encode(failure); !errors.Is(err, failure) || sink.Len() != 0 {
		t.Fatalf("err=%v, written=%d", err, sink.Len())
	}
}
