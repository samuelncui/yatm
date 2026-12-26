// Package compression writes and reads Zstandard and LZ4 streams made of independently decodable frames.
//
// A stream is a sequence of RFC 8878 Zstandard frames or LZ4 frames. Every data frame declares its
// content size and holds at most the writer's frame size of plaintext, MaxFrameBytes at most.
// Checksums cover every byte once; Raw frames store content as it is in uncompressed blocks, and their
// headers tell them from compressed ones. Readers skip skippable frames, which both formats share.
package compression

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/samuelncui/yatm/entity"
)

// ChunkBytes is the frame size of a StreamWriter whose options name none.
const ChunkBytes = 16 << 20

// MinFrameBytes is the smallest frame size and the step between frame sizes.
const MinFrameBytes = 1 << 20

// MaxFrameBytes is the largest frame size, and the most plaintext a reader accepts in one frame: the
// largest window `zstd -d` decodes without options.
const MaxFrameBytes = entity.MaxCompressionFrameMiB * MinFrameBytes

const (
	zstdMagic      = 0xFD2FB528
	skippableMagic = 0x184D2A50 // the low four bits are free; shared by Zstandard and LZ4
	maxBlockBytes  = 128 << 10
	minBlockBytes  = 64 << 10 // the smallest full block an encoder level emits, LevelFastest's

	// Frame_Header_Descriptor bits.
	checksumFlag      = 1 << 2
	reservedFlag      = 1 << 3
	singleSegmentFlag = 1 << 5
)

// errClosed reports a call after Close or Abort.
var errClosed = errors.New("compressed stream is closed")

// Algorithm names a compression format; its string is also the encoding name.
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

// CheckFrameBytes returns an error unless bytes is an explicit frame size: 1 to 128 whole MiB.
func CheckFrameBytes(bytes int64) error {
	if bytes < MinFrameBytes || bytes > MaxFrameBytes || bytes%MinFrameBytes != 0 {
		return fmt.Errorf("compression frame size must be 1 to %d whole MiB, bytes=%d", MaxFrameBytes/MinFrameBytes, bytes)
	}
	return nil
}

// StreamOptions selects the format and the parallel work of a StreamWriter. At most Workers+3 reused
// chunk buffers exist, each holding up to the frame size of plaintext and its encoded frame.
type StreamOptions struct {
	// Algorithm is the frame format.
	Algorithm Algorithm
	// Level is the compression level; the zero value is LevelDefault. Zstandard maps Fastest, Default,
	// Better and Best to klauspost's SpeedFastest, SpeedDefault, SpeedBetterCompression and
	// SpeedBestCompression; LZ4's mapping is documented on lz4Level.
	Level Level
	// Workers is the number of compressing goroutines; <=0 means runtime.GOMAXPROCS(0).
	Workers int
	// FrameBytes is the most plaintext a frame holds; 0 means ChunkBytes. A StreamWriter fails at its
	// first call with any other value that CheckFrameBytes refuses.
	FrameBytes int
}

// frameBytes returns the frame size the options select.
func (o StreamOptions) frameBytes() int {
	if o.FrameBytes == 0 {
		return ChunkBytes
	}
	return o.FrameBytes
}

// StreamWriter writes plaintext as ordered frames of one algorithm to dst, on one output goroutine and
// in submission order. Workers goroutines compress; content of Raw frames goes to the output goroutine as
// it is, which copies it nowhere but to dst.
//
// All methods must be called from one goroutine, and Close or Abort must be called to stop the
// internal goroutines. Only the output goroutine writes dst and calls Mark callbacks. A dst write
// error or an encoder error is sticky: later calls return it, queued marks are not called and
// nothing more is written.
type StreamWriter struct {
	dst  io.Writer
	opts StreamOptions
	cur  *chunk // plaintext of the frame being filled, always owned by the caller
	// rawLeft is the plaintext that still goes into Raw frames, and frameLeft the part of it that the Raw
	// frame being written needs.
	rawLeft, frameLeft uint64
	closed             bool        // whether the goroutines were stopped
	free               chan *chunk // reusable chunks returned by the output goroutine
	jobs               chan *chunk // submitted chunks waiting for a worker
	queue              chan entry  // frames and marks in submission order
	wg                 sync.WaitGroup

	mu   sync.Mutex
	err  error         // sticky failure shared with the internal goroutines
	done chan struct{} // closed with the first sticky failure
}

// chunk carries one frame from submission to output; its buffers are reused.
type chunk struct {
	in   []byte        // plaintext
	out  []byte        // encoded frame
	done chan struct{} // receives once a worker has handled the chunk
}

// entry is one ordered output step: a compressed frame, a piece of a Raw frame or a mark.
type entry struct {
	frame *chunk
	raw   rawPiece
	mark  func(physical uint64)
}

// rawPiece is content of one Raw frame.
type rawPiece struct {
	data    []byte
	starts  uint64 // the content size of the frame that data starts, 0 inside a frame
	release func() // called once data is written, unless nil
}

// NewStreamWriter starts the workers and the output goroutine for dst.
func NewStreamWriter(dst io.Writer, opts StreamOptions) *StreamWriter {
	// Resolve the option defaults.
	workers := opts.Workers
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	pending := workers + 2 // chunks submitted but not yet written; another submission blocks
	opts.FrameBytes = opts.frameBytes()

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
	if err := CheckFrameBytes(int64(opts.FrameBytes)); err != nil {
		w.fail(err)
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

// Write appends plaintext, which it copies.
func (w *StreamWriter) Write(p []byte) (int, error) {
	if w.rawLeft > 0 {
		p = slices.Clone(p)
	}
	if err := w.WriteOwned(p, nil); err != nil {
		return 0, err
	}
	return len(p), nil
}

// WriteOwned appends plaintext that stays unchanged until the writer calls release, once and from any
// goroutine, also when it fails. Compressed frames copy it, and submit a frame each time it reaches the
// frame size; a Raw frame takes it without a copy.
func (w *StreamWriter) WriteOwned(p []byte, release func()) error {
	if release == nil {
		release = func() {}
	}
	err := w.failed()
	if err == nil && w.rawLeft > 0 && uint64(len(p)) > w.rawLeft {
		err = fmt.Errorf("%d bytes exceed the %d left of the Raw frames", len(p), w.rawLeft)
	}
	if err != nil || len(p) == 0 {
		release()
		return err
	}

	// The output goroutine releases the bytes behind their last piece.
	if w.rawLeft > 0 {
		for len(p) > 0 {
			var piece rawPiece
			if w.frameLeft == 0 {
				w.frameLeft = min(w.rawLeft, uint64(w.opts.FrameBytes))
				piece.starts = w.frameLeft
			}
			n := min(uint64(len(p)), w.frameLeft)
			piece.data, p = p[:n], p[n:]
			if len(p) == 0 {
				piece.release = release
			}
			w.rawLeft, w.frameLeft = w.rawLeft-n, w.frameLeft-n
			w.queue <- entry{raw: piece}
		}
		return nil
	}

	// Fill the pending frame up to the frame size and submit it once full.
	defer release()
	for len(p) > 0 {
		n := min(len(p), w.opts.FrameBytes-len(w.cur.in))
		w.cur.in = append(w.cur.in, p[:n]...)
		p = p[n:]
		if len(w.cur.in) == w.opts.FrameBytes {
			w.submit()
		}
	}
	return w.failed()
}

// Raw ends the pending frame and stores the next size bytes of plaintext in Raw frames. Plaintext behind
// them is compressed; Raw(0) gives up those not begun yet and otherwise does nothing. A Raw frame that has
// begun must be complete.
func (w *StreamWriter) Raw(size uint64) error {
	if size == 0 && w.rawLeft == 0 {
		return w.failed()
	}
	if err := w.endFrame(); err != nil {
		return err
	}
	w.rawLeft = size
	return nil
}

// RawFrameLeft returns the plaintext that the Raw frame being written still needs.
func (w *StreamWriter) RawFrameLeft() uint64 { return w.frameLeft }

// endFrame submits the pending plaintext as one frame; it does nothing when nothing is pending.
func (w *StreamWriter) endFrame() error {
	if err := w.failed(); err != nil {
		return err
	}
	if w.frameLeft > 0 {
		return fmt.Errorf("a Raw frame still needs %d bytes", w.frameLeft)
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
	if err := w.endFrame(); err != nil {
		w.fail(err)
	}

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
	w.jobs <- c
	w.queue <- entry{frame: c}
	w.cur = next
}

// work encodes submitted chunks with a single-threaded encoder of its own, which it takes with the first
// chunk: Raw frames need none.
func (w *StreamWriter) work() {
	defer w.wg.Done()
	pool := w.opts.encoderPool()
	var encode encodeFunc
	var err error
	for c := range w.jobs {
		if encode == nil && w.failed() == nil {
			if encode, _ = pool.Get().(encodeFunc); encode == nil {
				if encode, err = w.opts.encoder(); err != nil {
					w.fail(err)
				}
			}
		}

		// A failed stream hands chunks back unencoded; nothing more is written.
		if w.failed() == nil {
			if c.out, err = encode(c.out[:0], c.in); err != nil {
				w.fail(err)
			}
		}
		c.done <- struct{}{}
	}

	// Keep the encoder for another writer unless it failed.
	if encode != nil && err == nil {
		pool.Put(encode)
	}
}

// encodeFunc appends the compressed frame of src to dst.
type encodeFunc func(dst, src []byte) ([]byte, error)

// encoderPools keeps the encoders of writers that ended, by their encoderKey, because small files have a
// writer each.
var encoderPools sync.Map

type encoderKey struct {
	algorithm Algorithm
	level     Level
}

func (o StreamOptions) encoderPool() *sync.Pool {
	pool, _ := encoderPools.LoadOrStore(encoderKey{o.Algorithm, o.Level}, new(sync.Pool))
	return pool.(*sync.Pool)
}

// encoder makes a new encoder.
func (o StreamOptions) encoder() (encodeFunc, error) {
	if o.Algorithm == LZ4 {
		enc, err := newLZ4Encoder(o.Level)
		if err != nil {
			return nil, err
		}
		return enc.appendFrame, nil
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
		zstd.WithSingleSegment(true), // keeps Frame_Content_Size for content below 256 bytes; Raw frames have no single segment
		zstd.WithZeroFrames(true))
	if err != nil {
		return nil, fmt.Errorf("create zstd encoder failed, %w", err)
	}
	return func(dst, src []byte) ([]byte, error) { return enc.EncodeAll(src, dst), nil }, nil
}

// output writes frames to dst in submission order and runs marks between them.
func (w *StreamWriter) output() {
	defer w.wg.Done()
	var physical uint64
	write := func(p []byte) {
		if len(p) == 0 || w.failed() != nil {
			return
		}
		n, err := w.dst.Write(p)
		physical += uint64(n)
		if err == nil && n < len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.fail(fmt.Errorf("write compressed frame failed, %w", err))
		}
	}
	raw := rawFrames{format: newRawFormat(w.opts.Algorithm), write: write}
	for e := range w.queue {
		switch {
		case e.frame != nil:
			// Write the frame once encoded, then return its chunk for reuse.
			c := e.frame
			<-c.done
			write(c.out)
			c.in = c.in[:0]
			w.free <- c
		case e.mark != nil:
			// Holding mu keeps a failure, and so Done, from overtaking a running mark.
			w.mu.Lock()
			if w.err == nil {
				e.mark(physical)
			}
			w.mu.Unlock()
		default:
			raw.add(e.raw)
			if e.raw.release != nil {
				e.raw.release()
			}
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

// Bound returns the most bytes that size bytes of plaintext occupy as the options' frames, written
// from a frame boundary. Each frame may store every block as is and adds its largest header, its block
// headers and its checksums; Raw frames are no larger.
func (o StreamOptions) Bound(size uint64) uint64 {
	if size == 0 {
		return 0
	}
	frameBytes := uint64(o.frameBytes())
	frames := (size + frameBytes - 1) / frameBytes
	if o.Algorithm == LZ4 {
		// Per frame the header, the end mark and the content checksum; per block its size word.
		blocks := frames + size/lz4RawBlockBytes
		return size + frames*(lz4HeaderBytes+4+4) + blocks*4
	}
	// Per frame the header and checksum; per block its 3-byte header.
	blocks := frames + size/minBlockBytes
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
