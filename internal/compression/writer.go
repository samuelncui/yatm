// Package compression writes and reads Zstandard and LZ4 streams made of independently decodable frames.
//
// A stream is a sequence of RFC 8878 Zstandard frames or LZ4 frames. Every data frame declares its
// content size and holds at most ChunkBytes plaintext bytes. Compressed frames carry a content
// checksum; Raw frames store excluded content in uncompressed blocks without one. Readers skip
// skippable frames, which both formats share.
package compression

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// ChunkBytes is the largest plaintext a data frame holds.
const ChunkBytes = 16 << 20

const (
	zstdMagic      = 0xFD2FB528
	skippableMagic = 0x184D2A50 // the low four bits are free; shared by Zstandard and LZ4
	maxBlockBytes  = 128 << 10

	// Frame_Header_Descriptor bits.
	checksumFlag      = 1 << 2
	reservedFlag      = 1 << 3
	singleSegmentFlag = 1 << 5
)

// errClosed reports a call after Close or Abort.
var errClosed = errors.New("compressed stream is closed")

// Algorithm names a compression format; its string is also the ACP encoding name.
type Algorithm string

const (
	Zstd Algorithm = "zstd"
	LZ4  Algorithm = "lz4"
)

// Level trades speed for ratio; the zero value is LevelDefault.
type Level uint8

const (
	LevelDefault Level = iota
	LevelFastest
	LevelBetter
	LevelBest
)

// StreamOptions selects the format and the parallel work of a StreamWriter. At most Workers+3 reused
// chunk buffers exist, each holding up to ChunkBytes of plaintext and its encoded frame.
type StreamOptions struct {
	// Algorithm is the frame format.
	Algorithm Algorithm
	// Level is the compression level; the zero value is LevelDefault. Zstandard maps Fastest, Default,
	// Better and Best to klauspost's SpeedFastest, SpeedDefault, SpeedBetterCompression and
	// SpeedBestCompression; LZ4's mapping is documented on lz4Level.
	Level Level
	// Workers is the number of compressing goroutines; <=0 means runtime.GOMAXPROCS(0).
	Workers int
}

// StreamWriter compresses plaintext into ordered frames of one algorithm on Workers goroutines and writes them
// to dst on one output goroutine, in submission order.
//
// All methods must be called from one goroutine, and Close or Abort must be called to stop the
// internal goroutines. Only the output goroutine writes dst and calls Mark callbacks. A dst write
// error or an encoder error is sticky: later calls return it, queued marks are not called and
// nothing more is written.
type StreamWriter struct {
	dst    io.Writer
	opts   StreamOptions
	cur    *chunk      // plaintext of the frame being filled, always owned by the caller
	raw    bool        // whether following frames store Raw blocks
	closed bool        // whether the goroutines were stopped
	free   chan *chunk // reusable chunks returned by the output goroutine
	jobs   chan *chunk // submitted chunks waiting for a worker
	queue  chan entry  // frames and marks in submission order
	wg     sync.WaitGroup

	mu   sync.Mutex
	err  error         // sticky failure shared with the internal goroutines
	done chan struct{} // closed with the first sticky failure
}

// chunk carries one frame from submission to output; its buffers are reused.
type chunk struct {
	in   []byte        // plaintext
	out  []byte        // encoded frame
	raw  bool          // whether the frame stores Raw blocks
	done chan struct{} // receives once a worker has handled the chunk
}

// entry is one ordered output step: exactly one field is set.
type entry struct {
	frame *chunk
	mark  func(physical uint64)
}

// NewStreamWriter starts the workers and the output goroutine for dst.
func NewStreamWriter(dst io.Writer, opts StreamOptions) *StreamWriter {
	// Resolve the option defaults.
	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	pending := workers + 2 // chunks submitted but not yet written; another submission blocks

	// The caller holds one chunk and the free list holds the rest, so submissions never exceed pending.
	w := &StreamWriter{
		dst:   dst,
		opts:  opts,
		cur:   newChunk(),
		free:  make(chan *chunk, pending),
		jobs:  make(chan *chunk, pending),
		queue: make(chan entry, 2*pending), // room for one mark per pending frame
		done:  make(chan struct{}),
	}
	for range pending {
		w.free <- newChunk()
	}

	// Start the workers and the single output goroutine.
	w.wg.Add(workers + 1)
	for range workers {
		go w.work()
	}
	go w.output()
	return w
}

func newChunk() *chunk {
	return &chunk{done: make(chan struct{}, 1)}
}

// Write appends plaintext to the pending frame and submits a frame each time it reaches ChunkBytes.
func (w *StreamWriter) Write(p []byte) (int, error) {
	written := 0
	for {
		if err := w.failed(); err != nil {
			return written, err
		}
		if len(p) == 0 {
			return written, nil
		}

		// Fill the pending frame up to ChunkBytes and submit it once full.
		n := min(len(p), ChunkBytes-len(w.cur.in))
		w.cur.in = append(w.cur.in, p[:n]...)
		p = p[n:]
		written += n
		if len(w.cur.in) == ChunkBytes {
			w.submit()
		}
	}
}

// SetRaw ends the pending frame, then selects whether following frames store Raw blocks instead of
// compressed ones.
func (w *StreamWriter) SetRaw(raw bool) error {
	if err := w.endFrame(); err != nil {
		return err
	}
	w.raw = raw
	return nil
}

// endFrame submits the pending plaintext as one frame; it does nothing when nothing is pending.
func (w *StreamWriter) endFrame() error {
	if err := w.failed(); err != nil {
		return err
	}
	if len(w.cur.in) > 0 {
		w.submit()
	}
	return nil
}

// Mark ends the pending frame, then queues fn after every frame submitted so far. The output
// goroutine calls fn once those frames are fully written, with the total bytes written to dst; fn
// must return promptly and must not call the StreamWriter.
func (w *StreamWriter) Mark(fn func(physical uint64)) error {
	if err := w.endFrame(); err != nil {
		return err
	}
	w.queue <- entry{mark: fn}
	return nil
}

// Done returns a channel that is closed once the writer calls no further mark: after a failure,
// after Abort, or when Close returns. A mark already running has returned by then, so a mark that
// has not run by the time Done is closed never runs.
func (w *StreamWriter) Done() <-chan struct{} { return w.done }

// Close submits the pending plaintext and stops the internal goroutines once everything submitted is
// written. A stream that never received plaintext writes nothing. After a failure, Close only stops the
// goroutines and returns the failure.
func (w *StreamWriter) Close() error {
	if w.closed {
		return w.failed()
	}

	// Submit the pending plaintext; a failure is sticky and returned below.
	_ = w.endFrame()

	// Stop the workers and the output goroutine once they drain what was submitted.
	close(w.jobs)
	close(w.queue)
	w.wg.Wait()
	w.closed = true
	err := w.failed()
	w.fail(errClosed)
	return err
}

// Abort stops the internal goroutines without writing pending plaintext or frames not yet written;
// queued marks are not called. It waits for a dst Write already in progress to return.
func (w *StreamWriter) Abort() {
	w.fail(errClosed)
	_ = w.Close()
}

// submit queues the caller's chunk as one frame. It first takes a free chunk to fill next, blocking
// while workers + 2 frames wait to be written.
func (w *StreamWriter) submit() {
	next := <-w.free
	c := w.cur
	c.raw = w.raw
	w.jobs <- c
	w.queue <- entry{frame: c}
	w.cur = next
}

// work encodes submitted chunks with its own single-threaded encoder.
func (w *StreamWriter) work() {
	defer w.wg.Done()
	encode, appendRaw, err := w.opts.encoder()
	if err != nil {
		w.fail(err)
	}
	for c := range w.jobs {
		// A failed stream hands chunks back unencoded; nothing more is written.
		if w.failed() == nil {
			if c.raw {
				c.out = appendRaw(c.out[:0], c.in)
			} else {
				var err error
				if c.out, err = encode(c.out[:0], c.in); err != nil {
					w.fail(err)
				}
			}
		}
		c.done <- struct{}{}
	}
}

// encoder returns the functions that append one compressed and one Raw frame for a chunk.
func (o StreamOptions) encoder() (encode func(dst, src []byte) ([]byte, error), raw func(dst, src []byte) []byte, err error) {
	if o.Algorithm == LZ4 {
		enc, err := newLZ4Encoder(o.Level)
		if err != nil {
			return nil, nil, err
		}
		return enc.appendFrame, appendLZ4RawFrame, nil
	}

	speed := zstd.SpeedDefault
	switch o.Level {
	case LevelFastest:
		speed = zstd.SpeedFastest
	case LevelBetter:
		speed = zstd.SpeedBetterCompression
	case LevelBest:
		speed = zstd.SpeedBestCompression
	}
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(speed),
		zstd.WithSingleSegment(true), // keeps Frame_Content_Size for content below 256 bytes
		zstd.WithZeroFrames(true))
	if err != nil {
		return nil, nil, fmt.Errorf("create zstd encoder failed, %w", err)
	}
	return func(dst, src []byte) ([]byte, error) { return enc.EncodeAll(src, dst), nil }, appendRawFrame, nil
}

// output writes encoded frames to dst in submission order and runs marks between them.
func (w *StreamWriter) output() {
	defer w.wg.Done()
	var physical uint64
	for e := range w.queue {
		switch {
		case e.frame != nil:
			// Write the frame once encoded, then return its chunk for reuse.
			c := e.frame
			<-c.done
			if w.failed() == nil {
				n, err := w.dst.Write(c.out)
				physical += uint64(n)
				if err == nil && n < len(c.out) {
					err = io.ErrShortWrite
				}
				if err != nil {
					w.fail(fmt.Errorf("write compressed frame failed, %w", err))
				}
			}
			c.in = c.in[:0]
			w.free <- c
		case e.mark != nil:
			// Holding mu keeps a failure, and so Done, from overtaking a running mark.
			w.mu.Lock()
			if w.err == nil {
				e.mark(physical)
			}
			w.mu.Unlock()
		}
	}
}

// fail records err unless an earlier failure is already sticky.
func (w *StreamWriter) fail(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = err
		close(w.done)
	}
}

// failed returns the sticky failure.
func (w *StreamWriter) failed() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Bound returns the most bytes that size bytes of plaintext occupy as frames of algorithm written
// from a frame boundary. Each frame of at most ChunkBytes may store every block as is and adds its
// largest header, its block headers and its checksums; Raw frames are smaller.
func Bound(algorithm Algorithm, size uint64) uint64 {
	if size == 0 {
		return 0
	}
	frames := (size + ChunkBytes - 1) / ChunkBytes
	if algorithm == LZ4 {
		// Per frame the header, end mark and content checksum; per block its size word and checksum.
		blocks := frames + size/lz4BlockBytes
		return size + frames*(lz4HeaderBytes+4+4) + blocks*(4+4)
	}
	// Per frame the header and checksum; per block of at most 128 KiB its 3-byte header.
	blocks := frames + size/maxBlockBytes
	return size + frames*(maxFrameHeader+4) + blocks*3
}

// MinPaddingBytes is the shortest padding frame: a skippable frame's magic number and payload size.
const MinPaddingBytes = 8

// AppendPadding appends a skippable frame of exactly n bytes, at least MinPaddingBytes, whose payload
// is zeros. Both formats' decoders skip it.
func AppendPadding(dst []byte, n int) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, skippableMagic)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(n-MinPaddingBytes))
	return append(dst, make([]byte, n-MinPaddingBytes)...)
}

// appendRawFrame appends a single-segment frame that stores src, at most ChunkBytes, in Raw blocks of
// at most 128 KiB. It uses the smallest Frame_Content_Size field and has no checksum.
func appendRawFrame(dst, src []byte) []byte {
	// Frame header: magic, Frame_Header_Descriptor and Frame_Content_Size.
	dst = binary.LittleEndian.AppendUint32(dst, zstdMagic)
	switch size := len(src); {
	case size < 256:
		dst = append(dst, singleSegmentFlag, byte(size))
	case size < 256+(1<<16):
		dst = append(dst, 1<<6|singleSegmentFlag)
		dst = binary.LittleEndian.AppendUint16(dst, uint16(size-256))
	default:
		dst = append(dst, 2<<6|singleSegmentFlag)
		dst = binary.LittleEndian.AppendUint32(dst, uint32(size))
	}

	// Raw blocks, the last flagged.
	for {
		n := min(len(src), maxBlockBytes)
		header := uint32(n) << 3 // Block_Type 0 is Raw
		if n == len(src) {
			header |= 1 // Last_Block
		}
		dst = append(dst, byte(header), byte(header>>8), byte(header>>16))
		dst = append(dst, src[:n]...)
		src = src[n:]
		if header&1 != 0 {
			return dst
		}
	}
}
