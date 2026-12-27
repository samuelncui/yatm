package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/samuelncui/yatm/internal/usertext"
)

var (
	// ErrTruncated reports a source that ended inside a frame, as a Tape file cut at early warning does.
	ErrTruncated = usertext.With(fmt.Errorf("compressed stream truncated, %w", io.ErrUnexpectedEOF), "The compressed data is incomplete. Use another copy of the file.")
	// ErrCorrupt reports a structural, checksum or decoding failure.
	ErrCorrupt = usertext.With(errors.New("compressed stream corrupt"), "The compressed data is damaged. Use another copy of the file.")
)

// maxFrameHeader is the longest frame header: the Zstandard magic, descriptor, window, dictionary ID
// and content size. The longest LZ4 header, 15 bytes, is shorter.
const maxFrameHeader = 4 + 1 + 1 + 4 + 8

// FrameAlgorithm returns the algorithm of the data frame that head, at least its first four bytes,
// starts; it is empty for anything else, a skippable frame included.
func FrameAlgorithm(head []byte) Algorithm {
	if len(head) < 4 {
		return ""
	}
	switch binary.LittleEndian.Uint32(head) {
	case zstdMagic:
		return Zstd
	case lz4Magic:
		return LZ4
	}
	return ""
}

// FrameInfo describes one frame of a stream.
type FrameInfo struct {
	// Offset is the physical offset of the frame's first byte within the reader's input.
	Offset uint64
	// Size is the frame's physical length, known once Skip or Decode completes.
	Size uint64
	// Skippable reports a skippable frame, whose payload carries no plaintext.
	Skippable bool
	// Algorithm is the format of a data frame; it is empty for a skippable frame.
	Algorithm Algorithm
	// ContentSize is the plaintext length a data frame declares, at most MaxFrameBytes.
	ContentSize uint64
	// PlainOffset is the plaintext the data frames before this one declare.
	PlainOffset uint64
}

// FrameError reports a damaged or truncated frame; it wraps ErrCorrupt or ErrTruncated.
type FrameError struct {
	// Frame holds the frame's offsets and, once its header was read, its algorithm and content size. Its
	// Size is unset; SkipDamaged finds it.
	Frame FrameInfo
	Err   error
}

func (e *FrameError) Error() string {
	return fmt.Sprintf("%v, plain_offset=%d content_size=%d", e.Err, e.Frame.PlainOffset, e.Frame.ContentSize)
}

func (e *FrameError) Unwrap() error { return e.Err }

// Discarder is a source that passes over bytes without copying them. Discard returns how many it passed,
// and an error, io.EOF at the source's end, when that is fewer than n.
type Discarder interface {
	Discard(n int64) (int64, error)
}

// FrameReader reads a stream one frame at a time and never reads past the end of the current frame.
// It is not safe for concurrent use. Any error other than a clean io.EOF from Next is sticky, and only
// SkipDamaged clears one. It passes over content that nobody asked for with the source's Discard, if it
// is a Discarder.
type FrameReader struct {
	src    io.Reader
	offset uint64
	plain  uint64 // plaintext of the frames consumed
	err    error
	frame  FrameInfo
	open   bool // the current frame's header is read but not the rest of the frame
	head   [maxFrameHeader]byte
	raw    rawFormat // the format of the current frame when it is a Raw one, else nil
	walk   frameWalker
	data   frameData
	stored rawData
	dec    *zstd.Decoder // of the open frame, from zstdDecoders
	lz4    *lz4.Reader   // of the open frame, from lz4Readers
}

// zstdDecoders and lz4Readers keep decoders that finished a frame, because small files have a reader each.
var zstdDecoders, lz4Readers sync.Pool

// NewFrameReader reads frames from src, counting physical offsets from its current position.
func NewFrameReader(src io.Reader) *FrameReader {
	return &FrameReader{src: src}
}

// Offset returns the physical offset of the first byte not yet read, which between frames is the end of
// the last frame consumed.
func (r *FrameReader) Offset() uint64 { return r.offset }

// Next reads the next frame header, first skipping the rest of a frame that was neither skipped nor
// decoded. It returns io.EOF only when the source ends cleanly before a frame.
func (r *FrameReader) Next() (FrameInfo, error) {
	if r.err != nil {
		return FrameInfo{}, r.err
	}
	if r.open {
		if _, err := r.Skip(); err != nil {
			return FrameInfo{}, err
		}
	}

	// A source ending before the first magic byte ends the stream; ending later truncates the frame.
	r.frame, r.raw = FrameInfo{Offset: r.offset, PlainOffset: r.plain}, nil
	if _, err := io.ReadFull(r.src, r.head[:1]); err != nil {
		if err == io.EOF {
			return FrameInfo{}, io.EOF
		}
		return FrameInfo{}, r.fail(fmt.Errorf("read frame at offset %d failed, %w", r.offset, err))
	}
	r.offset++
	if err := r.readFull(r.head[1:4]); err != nil {
		return FrameInfo{}, r.fail(err)
	}

	// Parse the header that the magic number selects.
	switch magic := binary.LittleEndian.Uint32(r.head[:4]); {
	case magic&^0xF == skippableMagic:
		if err := r.readFull(r.head[4:8]); err != nil {
			return FrameInfo{}, r.fail(err)
		}
		r.frame.Skippable = true
		r.walk = frameWalker{r: r, body: uint64(binary.LittleEndian.Uint32(r.head[4:8])), last: true}
	case magic == zstdMagic:
		r.frame.Algorithm = Zstd
		if err := r.readZstdHeader(); err != nil {
			return FrameInfo{}, r.fail(err)
		}
	case magic == lz4Magic:
		r.frame.Algorithm = LZ4
		if err := r.readLZ4Header(); err != nil {
			return FrameInfo{}, r.fail(err)
		}
	default:
		return FrameInfo{}, r.fail(fmt.Errorf("frame at offset %d has unknown magic %#08x, %w",
			r.frame.Offset, magic, ErrCorrupt))
	}
	if !r.frame.Skippable && r.frame.ContentSize > MaxFrameBytes {
		return FrameInfo{}, r.fail(fmt.Errorf("frame at offset %d declares %d bytes above the %d-byte maximum, %w",
			r.frame.Offset, r.frame.ContentSize, MaxFrameBytes, ErrCorrupt))
	}
	r.open = true
	return r.frame, nil
}

// Skip consumes the rest of the current frame without decoding it, walking data frames by their
// block headers.
func (r *FrameReader) Skip() (FrameInfo, error) {
	if err := r.current(); err != nil {
		return FrameInfo{}, err
	}
	if err := r.skip(); err != nil {
		return FrameInfo{}, r.fail(err)
	}
	return r.finish(), nil
}

// skip passes over the rest of the current frame. The size of a Raw frame follows from its header.
func (r *FrameReader) skip() error {
	if r.raw != nil {
		return r.discard(r.frame.Offset + r.raw.frameBytes(r.frame.ContentSize) - r.offset)
	}
	return r.walk.skip()
}

// SkipDamaged consumes the rest of a frame whose plaintext failed to decode or verify and clears that
// failure, so Next reads on after the frame. A frame whose own structure is damaged or cut short has no
// known end and keeps its failure.
func (r *FrameReader) SkipDamaged() (FrameInfo, error) {
	// Only a decoding failure leaves the walker able to find the frame's end.
	var damaged *FrameError
	if !r.open || !errors.As(r.err, &damaged) || r.walk.err != nil && r.walk.err != io.EOF {
		if r.err != nil {
			return FrameInfo{}, r.err
		}
		return FrameInfo{}, errors.New("no damaged compressed frame to skip")
	}

	// Walk to the frame's end.
	if err := r.skip(); err != nil {
		return FrameInfo{}, r.fail(err)
	}
	r.err = nil
	return r.finish(), nil
}

// Decode writes the plaintext of the current frame to dst, verifying its checksum and that its length
// equals the declared content size. A frame using a window larger than MaxFrameBytes is corrupt. A
// skippable frame is skipped and writes nothing.
func (r *FrameReader) Decode(dst io.Writer) (FrameInfo, error) {
	if err := r.current(); err != nil {
		return FrameInfo{}, err
	}
	if r.frame.Skippable {
		return r.Skip()
	}

	// Copy the checked plaintext; a dst failure leaves the source inside the frame.
	data, err := r.plaintext()
	if err != nil {
		return FrameInfo{}, err
	}
	if _, err := io.Copy(dst, data); err != nil {
		if r.err == nil {
			r.err = fmt.Errorf("write decoded frame at offset %d failed, %w", r.frame.Offset, err)
		}
		return FrameInfo{}, r.err
	}
	return r.frame, nil
}

// Plaintext returns a reader of the current data frame's plaintext with the checks Decode makes: it
// reports io.EOF once the whole frame is consumed and verified. Next skips what it leaves unread.
func (r *FrameReader) Plaintext() (io.Reader, error) {
	if err := r.current(); err != nil {
		return nil, err
	}
	if r.frame.Skippable {
		return nil, errors.New("a skippable frame has no plaintext")
	}
	return r.plaintext()
}

// readZstdHeader reads the rest of a Zstandard frame header after its magic number.
func (r *FrameReader) readZstdHeader() error {
	// The descriptor determines the lengths of the optional header fields.
	if err := r.readFull(r.head[4:5]); err != nil {
		return err
	}
	descriptor := r.head[4]
	if descriptor&reservedFlag != 0 {
		return fmt.Errorf("frame at offset %d sets a reserved header bit, %w", r.frame.Offset, ErrCorrupt)
	}
	single := descriptor&singleSegmentFlag != 0
	fcsBytes := [4]int{0, 2, 4, 8}[descriptor>>6]
	if single && fcsBytes == 0 {
		fcsBytes = 1
	}
	size := 5 + [4]int{0, 1, 2, 4}[descriptor&3] + fcsBytes
	if !single {
		size++ // Window_Descriptor
	}

	// Read the fields and decode Frame_Content_Size, the last one.
	if err := r.readFull(r.head[5:size]); err != nil {
		return err
	}
	fcs := r.head[size-fcsBytes : size]
	switch fcsBytes {
	case 0:
		return fmt.Errorf("frame at offset %d declares no content size, %w", r.frame.Offset, ErrCorrupt)
	case 1:
		r.frame.ContentSize = uint64(fcs[0])
	case 2:
		r.frame.ContentSize = uint64(binary.LittleEndian.Uint16(fcs)) + 256
	case 4:
		r.frame.ContentSize = uint64(binary.LittleEndian.Uint32(fcs))
	case 8:
		r.frame.ContentSize = binary.LittleEndian.Uint64(fcs)
	}
	r.walk = frameWalker{r: r, pending: r.head[:size], checksum: descriptor&checksumFlag != 0}
	if descriptor == zstdRawDescriptor && r.head[5] == zstdRawWindow && r.frame.ContentSize > 0 {
		r.raw = newRawFormat(Zstd)
	}
	return nil
}

// readLZ4Header reads the rest of an LZ4 frame header after its magic number and checks its
// descriptor.
func (r *FrameReader) readLZ4Header() error {
	// FLG and BD select the optional fields; a reserved bit or an unknown version makes the frame corrupt.
	if err := r.readFull(r.head[4:6]); err != nil {
		return err
	}
	flg, bd := r.head[4], r.head[5]
	maxBlock := uint64(1) << (8 + 2*(bd>>4&7))
	switch {
	case flg>>lz4VersionShift != 1:
		return fmt.Errorf("frame at offset %d has LZ4 version %d, %w", r.frame.Offset, flg>>lz4VersionShift, ErrCorrupt)
	case flg&lz4ReservedFlag != 0 || bd&0x8F != 0 || bd>>4&7 < 4:
		return fmt.Errorf("frame at offset %d sets a reserved header bit or size, %w", r.frame.Offset, ErrCorrupt)
	case flg&lz4DictFlag != 0:
		return fmt.Errorf("frame at offset %d uses a dictionary, %w", r.frame.Offset, ErrCorrupt)
	case flg&lz4SizeFlag == 0:
		return fmt.Errorf("frame at offset %d declares no content size, %w", r.frame.Offset, ErrCorrupt)
	}

	// Read the content size and the header checksum, then verify the checksum of the descriptor.
	const size = 6 + 8
	if err := r.readFull(r.head[6 : size+1]); err != nil {
		return err
	}
	if r.head[size] != lz4HeaderChecksum(r.head[4:size]) {
		return fmt.Errorf("frame at offset %d has a bad header checksum, %w", r.frame.Offset, ErrCorrupt)
	}
	r.frame.ContentSize = binary.LittleEndian.Uint64(r.head[6:14])
	r.walk = frameWalker{r: r, pending: r.head[:size+1], checksum: flg&lz4SumFlag != 0,
		lz4: true, maxBlock: maxBlock, blockSum: flg&lz4BlockSumFlag != 0}
	if flg == 1<<lz4VersionShift|lz4IndepFlag|lz4SizeFlag|lz4SumFlag && bd == lz4RawBlockBD && r.frame.ContentSize > 0 {
		r.raw = newRawFormat(LZ4)
	}
	return nil
}

// plaintext starts decoding the current data frame. Its reader reports io.EOF only after the whole
// frame is consumed and the decoder checked its plaintext length.
func (r *FrameReader) plaintext() (io.Reader, error) {
	if r.raw != nil {
		r.stored.start(r)
		return &r.stored, nil
	}

	// A single-threaded decoder reads only the walker's frame bytes.
	var src io.Reader
	if r.frame.Algorithm == LZ4 {
		if r.lz4 == nil {
			r.lz4, _ = lz4Readers.Get().(*lz4.Reader)
		}
		if r.lz4 == nil {
			r.lz4 = lz4.NewReader(nil)
		}
		r.lz4.Reset(&r.walk)
		src = r.lz4
	} else {
		if r.dec == nil {
			r.dec, _ = zstdDecoders.Get().(*zstd.Decoder)
		}
		if r.dec == nil {
			dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(MaxFrameBytes))
			if err != nil {
				return nil, r.fail(fmt.Errorf("create zstd decoder failed, %w", err))
			}
			r.dec = dec
		}
		if err := r.dec.Reset(&r.walk); err != nil {
			return nil, r.fail(fmt.Errorf("reset zstd decoder failed, %w", err))
		}
		src = r.dec
	}
	r.data = frameData{r: r, src: src}
	return &r.data, nil
}

// current returns the sticky failure, or an error when Next has not opened a frame.
func (r *FrameReader) current() error {
	if r.err != nil {
		return r.err
	}
	if !r.open {
		return errors.New("no compressed frame is open; call Next first")
	}
	return nil
}

// finish closes the current frame after its last byte is consumed, and gives its decoder back.
func (r *FrameReader) finish() FrameInfo {
	if r.dec != nil {
		zstdDecoders.Put(r.dec)
		r.dec = nil
	}
	if r.lz4 != nil {
		lz4Readers.Put(r.lz4)
		r.lz4 = nil
	}
	r.open = false
	r.frame.Size = r.offset - r.frame.Offset
	r.plain += r.frame.ContentSize
	return r.frame
}

// fail makes err sticky, naming the current frame when err is damage to it.
func (r *FrameReader) fail(err error) error {
	r.err = err
	if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrTruncated) {
		r.err = &FrameError{Frame: r.frame, Err: err}
	}
	return r.err
}

// readFull reads bytes the current frame requires; a source ending first truncates the frame.
func (r *FrameReader) readFull(p []byte) error {
	n, err := io.ReadFull(r.src, p)
	r.offset += uint64(n)
	switch {
	case err == io.EOF || err == io.ErrUnexpectedEOF:
		return fmt.Errorf("frame at offset %d ends at offset %d, %w", r.frame.Offset, r.offset, ErrTruncated)
	case err != nil:
		return fmt.Errorf("read frame at offset %d failed, %w", r.frame.Offset, err)
	}
	return nil
}

// discard passes over n bytes the current frame requires.
func (r *FrameReader) discard(n uint64) error {
	source, ok := r.src.(Discarder)
	if !ok {
		source = copyDiscarder{r.src}
	}
	passed, err := source.Discard(int64(n))
	r.offset += uint64(passed)
	switch {
	case err == io.EOF || err == io.ErrUnexpectedEOF:
		return fmt.Errorf("frame at offset %d ends at offset %d, %w", r.frame.Offset, r.offset, ErrTruncated)
	case err != nil:
		return fmt.Errorf("read frame at offset %d failed, %w", r.frame.Offset, err)
	}
	return nil
}

// copyDiscarder passes over the bytes of a source that is no Discarder.
type copyDiscarder struct{ io.Reader }

func (d copyDiscarder) Discard(n int64) (int64, error) { return io.CopyN(io.Discard, d.Reader, n) }

// frameWalker yields the bytes of the current frame and then io.EOF. It parses each block header as it
// passes, so neither Skip nor the decoder can read beyond the frame.
type frameWalker struct {
	r        *FrameReader
	pending  []byte // header bytes already read and not yet yielded
	block    [4]byte
	body     uint64 // bytes of the current block payload, checksum or skippable payload still unread
	last     bool   // the last block header has been read
	checksum bool   // the 4-byte checksum still follows the last block
	err      error  // sticky, including io.EOF at the frame end

	lz4      bool   // the frame is LZ4: 4-byte block size words, an end mark and optional block checksums
	maxBlock uint64 // the largest block the LZ4 frame declares
	blockSum bool   // a 4-byte checksum follows each LZ4 block payload
}

func (w *frameWalker) Read(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if len(w.pending) == 0 && w.body == 0 {
		if w.err = w.advance(); w.err != nil {
			return 0, w.err
		}
	}

	// Yield buffered header bytes first, then pass the payload through from the source.
	if len(w.pending) > 0 {
		n := copy(p, w.pending)
		w.pending = w.pending[n:]
		return n, nil
	}
	n := min(uint64(len(p)), w.body)
	if w.err = w.r.readFull(p[:n]); w.err != nil {
		return 0, w.err
	}
	w.body -= n
	return int(n), nil
}

// skip passes over the rest of the frame.
func (w *frameWalker) skip() error {
	for {
		w.pending = nil
		if w.err == nil && w.body > 0 {
			w.err = w.r.discard(w.body)
			w.body = 0
		}
		if w.err == nil {
			w.err = w.advance()
		}
		if w.err == io.EOF {
			return nil
		}
		if w.err != nil {
			return w.err
		}
	}
}

// advance reads the next block header, or selects the checksum after the last block. It returns
// io.EOF at the frame end.
func (w *frameWalker) advance() error {
	if w.last {
		if !w.checksum {
			return io.EOF
		}
		w.checksum = false
		w.body = 4
		return nil
	}

	if w.lz4 {
		return w.advanceLZ4()
	}

	// Block header: Last_Block, Block_Type and Block_Size, which bounds the payload to 128 KiB.
	if err := w.r.readFull(w.block[:3]); err != nil {
		return err
	}
	header := uint32(w.block[0]) | uint32(w.block[1])<<8 | uint32(w.block[2])<<16
	size := uint64(header >> 3)
	if size > maxBlockBytes {
		return fmt.Errorf("frame at offset %d has a %d-byte block, %w", w.r.frame.Offset, size, ErrCorrupt)
	}
	switch header >> 1 & 3 {
	case 0, 2: // Raw, Compressed
		w.body = size
	case 1: // RLE stores one byte
		w.body = 1
	default:
		return fmt.Errorf("frame at offset %d has a reserved block type, %w", w.r.frame.Offset, ErrCorrupt)
	}
	w.last = header&1 != 0
	w.pending = w.block[:3]
	return nil
}

// advanceLZ4 reads an LZ4 block size word: zero is the end mark, otherwise the word is followed by
// the payload and, with block checksums, its 4-byte checksum.
func (w *frameWalker) advanceLZ4() error {
	if err := w.r.readFull(w.block[:]); err != nil {
		return err
	}
	word := binary.LittleEndian.Uint32(w.block[:])
	size := uint64(word &^ lz4StoredBlock)
	if size > w.maxBlock {
		return fmt.Errorf("frame at offset %d has a %d-byte block above its %d-byte maximum, %w",
			w.r.frame.Offset, size, w.maxBlock, ErrCorrupt)
	}
	w.last = word == 0
	w.body = size
	if w.blockSum && !w.last {
		w.body += 4
	}
	w.pending = w.block[:]
	return nil
}

// frameData yields the decoded plaintext of the current data frame and maps walker and decoder
// errors; the decoder checks the declared content size.
type frameData struct {
	r   *FrameReader
	src io.Reader // the format's decoder reading the walker
}

func (d *frameData) Read(p []byte) (int, error) {
	r := d.r
	if r.err != nil {
		return 0, r.err
	}
	if !r.open {
		return 0, io.EOF // the frame ended, and its decoder may serve another one
	}
	n, err := d.src.Read(p)
	switch {
	case r.walk.err != nil && r.walk.err != io.EOF:
		// The walker's truncation or corruption explains the decoder failure it caused.
		return 0, r.fail(r.walk.err)
	case err == io.EOF:
		r.finish()
		return n, io.EOF
	case err != nil:
		return 0, r.fail(fmt.Errorf("decode frame at offset %d failed, %w: %w", r.frame.Offset, ErrCorrupt, err))
	}
	return n, nil
}

// rawData yields the content of the current Raw frame, which its source hands straight to the caller. The
// frame's header says how large it is, so all that lies between the content must be what the writer puts there.
type rawData struct {
	r     *FrameReader
	block uint64 // content of the open block still unread
	left  uint64 // content of the blocks behind it
	// between is what comes before the next content, or before the frame's end.
	between []byte
	buffer  [2 * maxRawHeader]byte
}

func (d *rawData) start(r *FrameReader) {
	d.r, d.left, d.between = r, r.frame.ContentSize, d.buffer[:0:maxRawHeader]
	d.open()
}

// open begins the next block.
func (d *rawData) open() {
	d.block = min(d.left, d.r.raw.blockBytes())
	d.left -= d.block
	d.between = d.r.raw.appendBlock(d.between, d.block, d.left == 0)
}

func (d *rawData) Read(p []byte) (int, error) {
	r := d.r
	if r.err != nil || len(p) == 0 {
		return 0, r.err
	}
	if len(d.between) > 0 {
		found := d.buffer[maxRawHeader:][:len(d.between)]
		if err := r.readFull(found); err != nil {
			return 0, r.fail(err)
		}
		if !bytes.Equal(found, d.between) {
			return 0, r.fail(fmt.Errorf("Raw frame at offset %d is damaged before offset %d, %w", r.frame.Offset, r.offset, ErrCorrupt))
		}
		d.between = d.between[:0]
	}
	if d.block == 0 {
		r.finish()
		return 0, io.EOF
	}

	n := min(uint64(len(p)), d.block)
	if err := r.readFull(p[:n]); err != nil {
		return 0, r.fail(err)
	}
	r.raw.add(p[:n])
	if d.block -= n; d.block == 0 {
		d.between = r.raw.appendEnd(d.between, d.left == 0)
		if d.left > 0 {
			d.open()
		}
	}
	return int(n), nil
}

// streamReader decodes the data frames of one stream in order.
type streamReader struct {
	frames *FrameReader
	data   io.Reader // plaintext of the current data frame, nil between frames
}

// NewStreamReader decodes every data frame of src in order and skips skippable frames. A data frame
// must declare its content size, at most MaxFrameBytes.
func NewStreamReader(src io.Reader) io.ReadCloser {
	return &streamReader{frames: NewFrameReader(src)}
}

func (s *streamReader) Read(p []byte) (int, error) {
	for {
		// Return plaintext of the open frame until it ends.
		if s.data != nil {
			n, err := s.data.Read(p)
			if err != io.EOF {
				return n, err
			}
			s.data = nil
			if n > 0 {
				return n, nil
			}
			continue
		}

		// Open the next data frame; io.EOF here is the clean end of the stream.
		info, err := s.frames.Next()
		if err != nil {
			return 0, err
		}
		if info.Skippable {
			if _, err := s.frames.Skip(); err != nil {
				return 0, err
			}
			continue
		}
		if s.data, err = s.frames.plaintext(); err != nil {
			return 0, err
		}
	}
}

// Close releases the decoder.
func (s *streamReader) Close() error {
	if s.frames.dec != nil {
		s.frames.dec.Close()
	}
	return nil
}
