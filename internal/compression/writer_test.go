package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// part is one Mark-delimited run of plaintext written in one mode.
type part struct {
	data []byte
	raw  bool
}

var algorithms = []Algorithm{Zstd, LZ4}

// testOptions returns small bounded options for an algorithm.
func testOptions(algorithm Algorithm) StreamOptions {
	return StreamOptions{Algorithm: algorithm, Workers: 4}
}

// forAlgorithms runs fn as one subtest per algorithm.
func forAlgorithms(t *testing.T, fn func(t *testing.T, algorithm Algorithm)) {
	t.Helper()
	for _, algorithm := range algorithms {
		t.Run(string(algorithm), func(t *testing.T) { fn(t, algorithm) })
	}
}

func TestStreamRoundTrip(t *testing.T) {
	text := pseudoText(2*ChunkBytes+12345, 1)
	random := randomBytes(ChunkBytes+300000, 2)
	rng := rand.New(rand.NewPCG(3, 0))
	many := make([]part, 2000)
	for i := range many {
		start := rng.IntN(len(text) - 3000)
		many[i] = part{data: text[start : start+rng.IntN(3000)], raw: rng.IntN(3) == 0}
	}

	cases := []struct {
		name  string
		parts []part
	}{
		{"empty frames only", []part{{}, {raw: true}}},
		{"one byte", []part{{data: text[:1]}}},
		{"exactly one chunk", []part{{data: random[:ChunkBytes]}}},
		{"one chunk plus one byte", []part{{data: text[:ChunkBytes+1]}}},
		{"several chunks", []part{{data: text}}},
		{"random", []part{{data: random[:1<<20+17]}}},
		{"text", []part{{data: text[:5<<20]}}},
		{"mixed raw and compressed", []part{
			{data: text[:300], raw: true},
			{data: random[:1000]},
			{raw: true},
			{data: random[:ChunkBytes+5], raw: true},
			{data: text[:70000], raw: true},
			{data: text[:maxBlockBytes], raw: true},
			{data: text[:1]},
			{data: random[:1], raw: true},
		}},
		{"many boundaries", many},
	}
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stream, marks := writeParts(t, testOptions(algorithm), tc.parts)
				checkStream(t, algorithm, stream, tc.parts, marks)
			})
		}
	})
}

func TestStreamLevels(t *testing.T) {
	text := pseudoText(3<<20+5, 21)
	parts := []part{{data: text}, {data: text[:1000], raw: true}, {data: randomBytes(70000, 22)}}
	sizes := make(map[Algorithm]map[Level]int)
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		sizes[algorithm] = make(map[Level]int)
		for _, level := range []Level{LevelDefault, LevelFastest, LevelBetter, LevelBest} {
			opts := testOptions(algorithm)
			opts.Level = level
			stream, marks := writeParts(t, opts, parts)
			checkStream(t, algorithm, stream, parts, marks)
			sizes[algorithm][level] = len(stream)
		}

		// The default level is the zero value, and a stronger level never writes more on compressible text.
		if sizes[algorithm][LevelDefault] != len(mustWrite(t, testOptions(algorithm), parts)) {
			t.Fatal("zero Level differs from LevelDefault")
		}
		if sizes[algorithm][LevelBest] > sizes[algorithm][LevelFastest] {
			t.Fatalf("best level wrote %d bytes, fastest %d", sizes[algorithm][LevelBest], sizes[algorithm][LevelFastest])
		}
	})
}

func TestStreamWritersFollowingEachOther(t *testing.T) {
	// A writer takes over the encoder of an earlier one; what that one wrote changes no frame.
	small, large := []part{{data: pseudoText(5000, 23)}}, []part{{data: randomBytes(1<<20, 24)}, {data: pseudoText(2<<20, 25)}}
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, level := range []Level{LevelDefault, LevelFastest, LevelBetter, LevelBest} {
			opts := testOptions(algorithm)
			opts.Level = level
			want := mustWrite(t, opts, small)
			for range 3 {
				mustWrite(t, opts, large)
				if !bytes.Equal(mustWrite(t, opts, small), want) {
					t.Fatalf("level %d: the frames depend on an earlier stream", level)
				}
			}
		}
	})
}

// mustWrite returns the stream writeParts produces.
func mustWrite(t testing.TB, opts StreamOptions, parts []part) []byte {
	stream, _ := writeParts(t, opts, parts)
	return stream
}

func TestStreamWriterBoundary(t *testing.T) {
	forAlgorithms(t, testStreamWriterBoundary)
}

func testStreamWriterBoundary(t *testing.T, algorithm Algorithm) {
	var out bytes.Buffer
	w := NewStreamWriter(&out, StreamOptions{Algorithm: algorithm, Workers: 1})

	// Raw and Mark each end the pending frame: a compressed frame, a Raw frame, then a mark with nothing
	// pending that adds no frame.
	var marks []uint64 // appended on the output goroutine, read after Close
	write := func(s string) {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	write("compressed")
	if err := w.Raw(3); err != nil {
		t.Fatal(err)
	}
	write("raw")
	for range 2 {
		if err := w.Mark(func(physical uint64) { marks = append(marks, physical) }); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-w.Done():
		t.Fatal("Done is closed before Close")
	default:
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	<-w.Done()
	frames, plain, err := readFrames(out.Bytes(), true)
	if err != nil || string(plain) != "compressedraw" || len(frames) != 2 {
		t.Fatalf("frames = %+v, %q, %v", frames, plain, err)
	}
	if end := frames[1].Offset + frames[1].Size; !slices.Equal(marks, []uint64{end, end}) {
		t.Fatalf("marks = %v, want two at %d", marks, end)
	}
	if _, err := w.Write([]byte("late")); err == nil {
		t.Fatal("Write succeeded after Close")
	}
}

func TestBound(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		// Incompressible content written from a frame boundary, compressed or Raw, never exceeds the
		// bound; compressible content stays far below it.
		random := randomBytes(3*ChunkBytes+5, 12)
		for _, size := range []int{1, 255, 4096, maxBlockBytes, maxBlockBytes + 1, lz4BlockBytes + 1, ChunkBytes, ChunkBytes + 1, 3*ChunkBytes + 5} {
			for _, raw := range []bool{false, true} {
				stream := mustWrite(t, testOptions(algorithm), []part{{data: random[:size], raw: raw}})
				if bound := testOptions(algorithm).Bound(uint64(size)); uint64(len(stream)) > bound {
					t.Fatalf("size %d raw=%t: %d stream bytes above the %d-byte bound", size, raw, len(stream), bound)
				}
			}
		}
		text := pseudoText(ChunkBytes, 13)
		if stream := mustWrite(t, testOptions(algorithm), []part{{data: text}}); uint64(len(stream)) > testOptions(algorithm).Bound(uint64(len(text)))/2 {
			t.Fatalf("compressible text took %d bytes", len(stream))
		}
		if testOptions(algorithm).Bound(0) != 0 {
			t.Fatal("empty plaintext has a nonzero bound")
		}
	})
}

func TestPaddingFrames(t *testing.T) {
	// A padding frame has exactly the requested length, carries no plaintext and is skipped between
	// data frames.
	stream := mustWrite(t, testOptions(Zstd), []part{{data: []byte("before")}})
	for _, n := range []int{MinPaddingBytes, 9, 4096} {
		start := len(stream)
		stream = AppendPadding(stream, n)
		if len(stream)-start != n {
			t.Fatalf("padding of %d bytes appended %d", n, len(stream)-start)
		}
	}
	stream = append(stream, mustWrite(t, testOptions(LZ4), []part{{data: []byte("after")}})...)
	frames, plain, err := readFrames(stream, true)
	if err != nil || string(plain) != "beforeafter" || len(frames) != 5 {
		t.Fatalf("frames = %+v, %q, %v", frames, plain, err)
	}
	for i, n := range []uint64{MinPaddingBytes, 9, 4096} {
		if f := frames[i+1]; !f.Skippable || f.Size != n {
			t.Fatalf("padding frame %d = %+v, want %d skippable bytes", i, f, n)
		}
	}
	if FrameAlgorithm(stream) != Zstd || FrameAlgorithm(stream[frames[4].Offset:]) != LZ4 ||
		FrameAlgorithm(stream[frames[1].Offset:]) != "" || FrameAlgorithm(stream[:3]) != "" {
		t.Fatal("FrameAlgorithm misidentified a frame start")
	}
}

func TestStreamWriterBackpressure(t *testing.T) {
	forAlgorithms(t, testStreamWriterBackpressure)
}

func testStreamWriterBackpressure(t *testing.T, algorithm Algorithm) {
	const workers = 1
	dst := newGateWriter()
	w := NewStreamWriter(dst, StreamOptions{Algorithm: algorithm, Workers: workers})

	// Submit one frame more than the workers and the two extra pending frames allow, on one goroutine,
	// counting each completed submission.
	var submitted atomic.Int32
	done := make(chan error, 1)
	go func() {
		for i := range workers + 3 {
			s := fmt.Sprintf("frame%d,", i)
			if _, err := w.Write([]byte(s)); err != nil {
				done <- err
				return
			}
			if err := w.Mark(func(uint64) {}); err != nil {
				done <- err
				return
			}
			submitted.Add(1)
		}
		done <- w.Close()
	}()

	// While dst holds the first frame, the last submission waits for a free chunk.
	<-dst.entered
	time.Sleep(50 * time.Millisecond)
	if n := submitted.Load(); n != workers+2 {
		t.Fatalf("submitted %d frames while dst was blocked, want %d", n, workers+2)
	}
	close(dst.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := decodeAll(t, dst.buf.Bytes()); string(got) != "frame0,frame1,frame2,frame3," {
		t.Fatalf("plaintext = %q", got)
	}
}

func TestStreamWriterFailure(t *testing.T) {
	forAlgorithms(t, testStreamWriterFailure)
}

func testStreamWriterFailure(t *testing.T, algorithm Algorithm) {
	base := runtime.NumGoroutine()
	dst := &failingWriter{failAt: 3}
	w := NewStreamWriter(dst, StreamOptions{Algorithm: algorithm, Workers: 4})

	// Keep submitting frames and marks until the sticky dst failure surfaces.
	var marks []uint64 // appended on the output goroutine, read after Close
	data := pseudoText(4096, 9)
	var err error
	for i := 0; err == nil && i < 10000; i++ {
		if _, err = w.Write(data); err == nil {
			err = w.Mark(func(physical uint64) { marks = append(marks, physical) })
		}
	}
	if !errors.Is(err, errInjected) {
		t.Fatalf("submission error = %v, want the injected failure", err)
	}
	select {
	case <-w.Done():
	default:
		t.Fatal("Done is open after the sticky failure")
	}

	// Close returns the failure and stops every goroutine; marks after the failure never run.
	if err := w.Close(); !errors.Is(err, errInjected) {
		t.Fatalf("Close error = %v", err)
	}
	if _, err := w.Write(data); !errors.Is(err, errInjected) {
		t.Fatalf("Write after a failure = %v", err)
	}
	if len(marks) != 2 || marks[1] != dst.written {
		t.Fatalf("marks = %v after %d written bytes, want the two frames before the failure", marks, dst.written)
	}
	waitGoroutines(t, base)
}

func TestStreamWriterAbort(t *testing.T) {
	forAlgorithms(t, testStreamWriterAbort)
}

func testStreamWriterAbort(t *testing.T, algorithm Algorithm) {
	base := runtime.NumGoroutine()
	dst := newGateWriter()
	w := NewStreamWriter(dst, StreamOptions{Algorithm: algorithm, Workers: 2})

	// Queue two frames, a mark and pending plaintext while dst holds the first frame.
	marked := false // set on the output goroutine, read after Abort
	if _, err := w.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := w.Mark(func(uint64) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := w.Mark(func(uint64) { marked = true }); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("pending")); err != nil {
		t.Fatal(err)
	}
	<-dst.entered

	// Abort waits for the Write in progress and drops everything after it.
	aborted := make(chan struct{})
	go func() {
		w.Abort()
		close(aborted)
	}()
	for w.failed() == nil {
		time.Sleep(time.Millisecond)
	}
	close(dst.release)
	<-aborted
	if got := decodeAll(t, dst.buf.Bytes()); string(got) != "first" || marked {
		t.Fatalf("aborted stream = %q, marked = %t", got, marked)
	}
	select {
	case <-w.Done():
	default:
		t.Fatal("Done is open after Abort")
	}
	if _, err := w.Write([]byte("late")); err == nil {
		t.Fatal("Write succeeded after Abort")
	}
	waitGoroutines(t, base)
}

func BenchmarkStreamWriter(b *testing.B) {
	const chunks = 16
	for _, algorithm := range algorithms {
		for _, bc := range []struct {
			name string
			data []byte
		}{
			{"text", pseudoText(ChunkBytes, 1)},
			{"random", randomBytes(ChunkBytes, 2)},
		} {
			b.Run(fmt.Sprintf("%s/%s", algorithm, bc.name), func(b *testing.B) {
				var out countingWriter
				b.SetBytes(chunks * ChunkBytes)
				for b.Loop() {
					w := NewStreamWriter(&out, StreamOptions{Algorithm: algorithm, Workers: runtime.GOMAXPROCS(0)})
					for range chunks {
						if _, err := w.Write(bc.data); err != nil {
							b.Fatal(err)
						}
					}
					if err := w.Close(); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(out.n)/float64(b.N*chunks*ChunkBytes), "ratio")
			})
		}
	}
}

// BenchmarkStreamWriterSmallFrames ends a frame and queues a mark after every small file, as a
// compressed tar stream does at each member, so many small files compress in parallel.
func BenchmarkStreamWriterSmallFrames(b *testing.B) {
	const total = 64 << 20
	for _, algorithm := range algorithms {
		for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/text-%dKiB", algorithm, size>>10), func(b *testing.B) {
				data := pseudoText(size, 3)
				var out countingWriter
				b.SetBytes(total)
				for b.Loop() {
					w := NewStreamWriter(&out, StreamOptions{Algorithm: algorithm, Workers: runtime.GOMAXPROCS(0)})
					for range total / size {
						if _, err := w.Write(data); err != nil {
							b.Fatal(err)
						}
						if err := w.Mark(func(uint64) {}); err != nil {
							b.Fatal(err)
						}
					}
					if err := w.Close(); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(out.n)/float64(b.N*total), "ratio")
			})
		}
	}
}

func BenchmarkStreamReader(b *testing.B) {
	const chunks = 4
	for _, algorithm := range algorithms {
		for _, bc := range []struct {
			name string
			data []byte
		}{
			{"text", pseudoText(chunks*ChunkBytes, 1)},
			{"random", randomBytes(chunks*ChunkBytes, 2)},
		} {
			b.Run(fmt.Sprintf("%s/%s", algorithm, bc.name), func(b *testing.B) {
				stream, _ := writeParts(b, StreamOptions{Algorithm: algorithm}, []part{{data: bc.data}})
				b.SetBytes(int64(len(bc.data)))
				for b.Loop() {
					if _, err := io.Copy(io.Discard, NewStreamReader(bytes.NewReader(stream))); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// writeParts writes each part as frames followed by a mark, splitting writes unevenly, and returns
// the stream with the physical offsets the marks reported.
func writeParts(t testing.TB, opts StreamOptions, parts []part) ([]byte, []uint64) {
	t.Helper()
	var out bytes.Buffer
	var marks []uint64 // appended on the output goroutine, read after Close
	w := NewStreamWriter(&out, opts)
	splits := []int{1, 7, 4096, 1<<20 + 3}
	for i, p := range parts {
		if p.raw {
			if err := w.Raw(uint64(len(p.data))); err != nil {
				t.Fatal(err)
			}
		}
		for data, k := p.data, i; len(data) > 0; k++ {
			n := min(len(data), splits[k%len(splits)])
			if _, err := w.Write(data[:n]); err != nil {
				t.Fatal(err)
			}
			data = data[n:]
		}
		if err := w.Mark(func(physical uint64) { marks = append(marks, physical) }); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), marks
}

// checkStream verifies the plaintext, the frame layout implied by parts and the reported marks.
func checkStream(t *testing.T, algorithm Algorithm, stream []byte, parts []part, marks []uint64) {
	t.Helper()

	// Each part becomes ChunkBytes frames plus a remainder.
	type layout struct {
		size uint64
		raw  bool
	}
	var want []layout
	var plain []byte
	lastFrame := make([]int, len(parts)) // index of the last frame after each part, -1 before any
	for i, p := range parts {
		for data := p.data; len(data) > 0; data = data[min(len(data), ChunkBytes):] {
			want = append(want, layout{size: uint64(min(len(data), ChunkBytes)), raw: p.raw})
		}
		plain = append(plain, p.data...)
		lastFrame[i] = len(want) - 1
	}

	// The stream reader and both frame walks return the same frames and plaintext.
	if got := decodeAll(t, stream); !bytes.Equal(got, plain) {
		t.Fatalf("stream reader plaintext differs: %d bytes, want %d", len(got), len(plain))
	}
	skipped, _, err := readFrames(stream, false)
	if err != nil {
		t.Fatal(err)
	}
	decoded, got, err := readFrames(stream, true)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) || !slices.Equal(skipped, decoded) {
		t.Fatalf("Decode returned %d bytes, want %d; Skip frames equal Decode frames: %t",
			len(got), len(plain), slices.Equal(skipped, decoded))
	}

	// Frames are contiguous and declare their content size.
	if len(decoded) != len(want) {
		t.Fatalf("got %d frames, want %d", len(decoded), len(want))
	}
	var offset uint64
	for i, f := range decoded {
		if f.Offset != offset || f.Skippable || f.Algorithm != algorithm || f.ContentSize != want[i].size {
			t.Fatalf("frame %d = %+v, want offset %d, layout %+v", i, f, offset, want[i])
		}
		offset += f.Size
	}
	if offset != uint64(len(stream)) {
		t.Fatalf("frame sizes sum to %d, stream has %d bytes", offset, len(stream))
	}

	// Each mark reports the end of the last frame submitted before it.
	if len(marks) != len(parts) {
		t.Fatalf("got %d marks, want %d", len(marks), len(parts))
	}
	for i, frame := range lastFrame {
		var end uint64
		if frame >= 0 {
			end = decoded[frame].Offset + decoded[frame].Size
		}
		if marks[i] != end {
			t.Fatalf("mark %d = %d, want %d", i, marks[i], end)
		}
	}
}

// readFrames walks stream frame by frame with Skip, or with Decode when decode is set.
func readFrames(stream []byte, decode bool) ([]FrameInfo, []byte, error) {
	r := NewFrameReader(bytes.NewReader(stream))
	var frames []FrameInfo
	var plain bytes.Buffer
	for {
		if _, err := r.Next(); err == io.EOF {
			return frames, plain.Bytes(), nil
		} else if err != nil {
			return frames, plain.Bytes(), err
		}
		var info FrameInfo
		var err error
		if decode {
			info, err = r.Decode(&plain)
		} else {
			info, err = r.Skip()
		}
		if err != nil {
			return frames, plain.Bytes(), err
		}
		frames = append(frames, info)
	}
}

// decodeAll decodes stream with the stream reader.
func decodeAll(t testing.TB, stream []byte) []byte {
	t.Helper()
	r := NewStreamReader(bytes.NewReader(stream))
	defer r.Close()
	plain, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// pseudoText returns deterministic compressible text.
func pseudoText(n int, seed uint64) []byte {
	words := []string{"tape", "archive", "volume", "frame", "block", "stream", "library", "restore",
		"scan", "the", "of", "and", "media", "file", "record", "copy", "position", "checksum"}
	rng := rand.New(rand.NewPCG(seed, 0))
	text := make([]byte, 0, n+16)
	for len(text) < n {
		text = append(text, words[rng.IntN(len(words))]...)
		text = append(text, ' ')
	}
	return text[:n]
}

// randomBytes returns deterministic incompressible bytes.
func randomBytes(n int, seed uint64) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	data := make([]byte, n)
	_, _ = rand.NewChaCha8(key).Read(data)
	return data
}

// waitGoroutines fails unless the goroutine count returns to base.
func waitGoroutines(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines remain, want at most %d", runtime.NumGoroutine(), base)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var errInjected = errors.New("injected write failure")

// failingWriter fails its failAt-th Write.
type failingWriter struct {
	failAt  int
	calls   int
	written uint64
}

func (w *failingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls >= w.failAt {
		return 0, errInjected
	}
	w.written += uint64(len(p))
	return len(p), nil
}

// gateWriter signals each Write and holds it until release is closed.
type gateWriter struct {
	entered chan struct{}
	release chan struct{}
	buf     bytes.Buffer
}

func newGateWriter() *gateWriter {
	return &gateWriter{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

func (w *gateWriter) Write(p []byte) (int, error) {
	w.entered <- struct{}{}
	<-w.release
	return w.buf.Write(p)
}

// countingWriter discards bytes and counts them.
type countingWriter struct {
	n int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	return len(p), nil
}

func TestRawFrameBytes(t *testing.T) {
	// The size of a Raw frame follows from its content's alone, at every block boundary.
	for _, size := range []int{1, 255, 256, 65791, 65792, maxBlockBytes, maxBlockBytes + 1, 3*maxBlockBytes - 1, ChunkBytes} {
		if frame := rawFrame(Zstd, make([]byte, size)); uint64(len(frame)) != RawFrameBytes(size) {
			t.Fatalf("size=%d frame=%d computed=%d", size, len(frame), RawFrameBytes(size))
		}
	}
}

// rawFrame returns one Raw frame of content.
func rawFrame(algorithm Algorithm, content []byte) (frame []byte) {
	raw := rawFrames{format: newRawFormat(algorithm), write: func(p []byte) { frame = append(frame, p...) }}
	raw.add(rawPiece{data: content, starts: uint64(len(content))})
	return frame
}

// TestStreamWriterOwnedContent checks that Raw frames take content from where it lies, and that the writer
// gives all of it back once.
func TestStreamWriterOwnedContent(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		const mib = 1 << 20
		content := randomBytes(5*mib+123, 1)
		for _, failAt := range []int{0, 3} {
			dst := &sourceWriter{content: content, failingWriter: failingWriter{failAt: failAt}}
			w := NewStreamWriter(dst, StreamOptions{Algorithm: algorithm, Workers: 2, FrameBytes: mib})
			err := w.Raw(uint64(len(content)))
			var taken, released atomic.Int32
			for data := content; len(data) > 0; {
				n := min(len(data), 700_000)
				if writeErr := w.WriteOwned(data[:n], func() { released.Add(1) }); err == nil {
					err = writeErr
				}
				taken.Add(1)
				data = data[n:]
			}
			if closeErr := w.Close(); err == nil {
				err = closeErr
			}
			if taken.Load() != released.Load() {
				t.Fatalf("released %d of %d pieces", released.Load(), taken.Load())
			}
			if failAt > 0 {
				if !errors.Is(err, errInjected) {
					t.Fatalf("error = %v, want the injected failure", err)
				}
				continue
			}
			if err != nil || dst.direct != len(content) {
				t.Fatalf("%d of %d bytes came from the content itself, %v", dst.direct, len(content), err)
			}
		}

		// A Raw frame takes no more than it was opened for, and must be complete before another frame.
		w := NewStreamWriter(io.Discard, StreamOptions{Algorithm: algorithm, Workers: 1})
		defer w.Abort()
		if err := w.Raw(10); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(make([]byte, 11)); err == nil {
			t.Fatal("a Raw frame took more than its size")
		}
		if _, err := w.Write(make([]byte, 4)); err != nil || w.RawFrameLeft() != 6 {
			t.Fatalf("the frame needs %d more bytes, %v", w.RawFrameLeft(), err)
		}
		if err := w.Raw(0); err == nil {
			t.Fatal("a Raw frame ended before its size")
		}
	})
}

// sourceWriter counts the bytes written straight out of content.
type sourceWriter struct {
	failingWriter
	content []byte
	direct  int
}

func (w *sourceWriter) Write(p []byte) (int, error) {
	first, last := uintptr(unsafe.Pointer(&w.content[0])), uintptr(unsafe.Pointer(&w.content[len(w.content)-1]))
	if at := uintptr(unsafe.Pointer(&p[0])); at >= first && at <= last {
		w.direct += len(p)
	}
	if w.failAt == 0 {
		return len(p), nil
	}
	return w.failingWriter.Write(p)
}
