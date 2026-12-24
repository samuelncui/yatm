package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strconv"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"google.golang.org/protobuf/proto"
)

// tarRecordReader reads one Tape file's full records. Its byte offsets count from the beginning of
// partition zero: offset is the next byte returned to the consumer and next is the first byte of the
// next record the device returns. A retained record is the one ending at next.
type tarRecordReader struct {
	device             tarRecordDevice
	ctx                context.Context
	buffer, pending    []byte
	file, offset, next uint64
	retained           bool
	boundary           tape.RecordResult
	err                error
}

func (r *tarRecordReader) readRecord() error {
	// Keep the complete current record for later members, including headers already consumed.
	result, err := r.device.Read(r.ctx, r.buffer)
	if err != nil {
		// A current medium error is the member's own failure; every other device failure stops the lane.
		r.err = err
		if !tape.IsMediumError(err) {
			r.err = errors.Join(ErrReadUnavailable, err)
		}
		return r.err
	}
	if !result.AcceptedKnown || result.Bytes < 0 || result.Bytes > len(r.buffer) {
		r.err = errors.Join(ErrReadUnavailable, errors.New("tar read record byte count is invalid"))
		return r.err
	}
	if result.Filemark || result.EOD {
		if result.Bytes != 0 {
			r.err = errors.Join(ErrReadUnavailable, errors.New("tar boundary contains data"))
			return r.err
		}
		r.boundary = result
		return io.EOF
	}
	if result.Bytes == 0 {
		r.err = errors.Join(ErrReadUnavailable, io.ErrNoProgress)
		return r.err
	}

	// Every Tape file consists of full records, which byte offsets and logical objects rely on.
	if result.Bytes != len(r.buffer) {
		r.err = errors.Join(ErrReadUnavailable, errors.New("tar record is shorter than the recorded record bytes"))
		return r.err
	}
	if r.next > math.MaxUint64-uint64(result.Bytes) {
		r.err = errors.Join(ErrReadUnavailable, errors.New("tar read byte offset overflow"))
		return r.err
	}
	r.next += uint64(result.Bytes)
	r.retained = true
	r.pending = r.buffer
	return nil
}

// framed reports whether the next byte starts a compressed frame rather than a tar header, reading the
// next record when none is retained. A tar header starts a 512-byte block, so fewer than four bytes
// left in the record can only start a frame. At a boundary it reports false, and reading sees EOF.
func (r *tarRecordReader) framed() (bool, error) {
	if len(r.pending) == 0 {
		if r.err != nil {
			return false, r.err
		}
		if r.boundary.Filemark || r.boundary.EOD {
			return false, nil
		}
		if err := r.readRecord(); errors.Is(err, io.EOF) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return len(r.pending) < 4 || compression.FrameAlgorithm(r.pending) != "", nil
}

// drain reads the rest of the Tape file's records without parsing them, through its boundary.
func (r *tarRecordReader) drain() error {
	r.pending = nil
	for !r.boundary.Filemark && !r.boundary.EOD {
		if err := r.readRecord(); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}
	return nil
}

// recordStart returns the first byte of the retained record.
func (r *tarRecordReader) recordStart() uint64 { return r.next - uint64(len(r.buffer)) }

// position returns the Tape file and logical object the device returns next, past a filemark already
// read.
func (r *tarRecordReader) position() (file, object uint64, known bool) {
	file = r.file
	if r.boundary.Filemark {
		if file == math.MaxUint64 {
			return 0, 0, false
		}
		file++
	}
	object, _, known = entity.TarObject(file, r.next, uint32(len(r.buffer)))
	return file, object, known
}

// nextObject returns the logical object the device returns next, past a filemark already read.
func (r *tarRecordReader) nextObject() (uint64, bool) {
	_, object, known := r.position()
	return object, known
}

func (r *tarRecordReader) Read(data []byte) (int, error) {
	// A filemark/EOD is a physical boundary; actual read errors retain their original cause.
	if len(data) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.boundary.Filemark || r.boundary.EOD {
			return 0, io.EOF
		}
		if err := r.readRecord(); err != nil {
			return 0, err
		}
	}

	// Advance only consumed bytes; retained suffixes do not advance the device object again.
	n := copy(data, r.pending)
	if r.offset > math.MaxUint64-uint64(n) {
		r.err = errors.New("tar read byte offset overflow")
		return 0, r.err
	}
	r.pending = r.pending[n:]
	r.offset += uint64(n)
	return n, nil
}

type tarReadMember struct {
	reader     *tar.Reader
	header     *tar.Header
	start, end uint64
	xattrs     map[string][]byte
	// frames is a compressed member's plaintext, nil for a plain member.
	frames *tarFrameStream
}

// nextTarMember parses the plain member at the record reader's offset.
func nextTarMember(r *tarRecordReader) (*tarReadMember, error) {
	start := r.offset
	member, err := parseTarMember(r)
	if err != nil {
		return nil, err
	}

	// The exclusive member end includes padding regardless of its physical record boundaries.
	padded := uint64((member.header.Size + 511) / 512 * 512)
	if r.offset > math.MaxUint64-padded {
		return nil, errors.New("tar member byte offset overflow")
	}
	member.start, member.end = start, r.offset+padded
	return member, nil
}

// parseTarMember reads one member's header chain from r, a plain Tape file's records or a compressed
// one's plaintext, and returns the member with its payload reader over r. io.EOF reports the
// end-of-archive blocks or no further member.
func parseTarMember(r io.Reader) (*tarReadMember, error) {
	// Guard framing and total local-header allocation; archive/tar owns checksum/PAX parsing.
	var chain bytes.Buffer
	for {
		var block [512]byte
		if _, err := io.ReadFull(r, block[:]); err != nil {
			return nil, err
		}
		if bytes.Equal(block[:], make([]byte, 512)) {
			if chain.Len() != 0 {
				return nil, errors.New("tar local PAX header has no member")
			}
			if _, err := io.ReadFull(r, block[:]); err != nil {
				return nil, err
			}
			if !bytes.Equal(block[:], make([]byte, 512)) {
				return nil, errors.New("tar terminator second block is not zero")
			}
			return nil, io.EOF
		}
		kind := block[156]
		if kind != tar.TypeXHeader && kind != tar.TypeReg && kind != tar.TypeRegA {
			return nil, fmt.Errorf("unsupported tar member type, type=%d", kind)
		}
		chain.Write(block[:])
		if kind != tar.TypeXHeader {
			break
		}
		size, err := tarExtensionSize(block[124:136])
		if err != nil {
			return nil, err
		}
		padded := (size + 511) / 512 * 512
		if padded > tarMaxHeaderBytes-chain.Len()-512 {
			return nil, errors.New("tar local PAX chain exceeds metadata envelope")
		}
		payload := make([]byte, padded)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		if !tarZeroBytes(payload[size:]) {
			return nil, errors.New("tar PAX padding is not zero")
		}
		chain.Write(payload)
	}

	// The standard reader interprets the bounded chain and streams the original record payload.
	reader := tar.NewReader(io.MultiReader(bytes.NewReader(chain.Bytes()), r))
	header, err := reader.Next()
	if err != nil {
		return nil, fmt.Errorf("parse tar header failed, %w", err)
	}
	if header.Typeflag != tar.TypeReg || header.Size < 0 || header.Size > math.MaxInt64-511 {
		return nil, errors.New("unsupported tar regular member size/type")
	}
	if err := checkTarPath(header.Name); err != nil {
		return nil, err
	}

	// Decode raw PAX attributes; the engine owns their ordinary selection and generic limits.
	xattrs := make(map[string][]byte)
	for key, value := range header.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return nil, errors.New("tar sparse extensions are unsupported")
		}
		if !strings.HasPrefix(key, "SCHILY.xattr.") {
			continue
		}
		name := strings.TrimPrefix(key, "SCHILY.xattr.")
		if err := checkTarXattrName(name); err != nil {
			return nil, err
		}
		xattrs[name] = []byte(value)
	}
	return &tarReadMember{reader: reader, header: header, xattrs: xattrs}, nil
}

// openTarFrames parses the compressed member whose frames start at the record reader's offset and end
// at end, its locator's end.
func openTarFrames(r *tarRecordReader, end uint64) (*tarReadMember, error) {
	start := r.offset
	if end <= start || end-start > math.MaxInt64 {
		return nil, errors.New("tar member locator has an invalid frame extent")
	}
	frames := newTarFrameStream(io.LimitReader(r, int64(end-start)))
	member, err := parseTarMember(frames)
	if err != nil {
		return nil, err
	}
	member.start, member.end, member.frames = start, end, frames
	return member, nil
}

// tarFrameStream reads the plaintext of a compressed Tape file frame by frame, so that between frames
// the record reader's offset is a frame boundary.
type tarFrameStream struct {
	frames    *compression.FrameReader
	data      io.Reader             // plaintext of the open data frame; nil between frames
	left      uint64                // plaintext bytes the open frame still holds
	algorithm compression.Algorithm // the algorithm of the last data frame opened
}

// newTarFrameStream reads frames from src, which reads a record reader from its current offset.
func newTarFrameStream(src io.Reader) *tarFrameStream {
	return &tarFrameStream{frames: compression.NewFrameReader(src)}
}

func (f *tarFrameStream) Read(p []byte) (int, error) {
	for {
		if f.data == nil {
			if err := f.open(); err != nil {
				return 0, err
			}
		}
		n, err := f.data.Read(p)
		f.left -= uint64(min(uint64(n), f.left))
		if err == nil && f.left == 0 && n > 0 {
			err = f.close()
		}
		if err == io.EOF {
			f.data, err = nil, nil
		}
		if n > 0 || err != nil || len(p) == 0 {
			return n, err
		}
	}
}

// open opens the next data frame, skipping padding frames; io.EOF reports a clean end of the source.
func (f *tarFrameStream) open() error {
	for {
		info, err := f.frames.Next()
		if err != nil {
			return err
		}
		if !info.Skippable {
			f.data, err = f.frames.Plaintext()
			f.left, f.algorithm = info.ContentSize, info.Algorithm
			return err
		}
		if _, err := f.frames.Skip(); err != nil {
			return err
		}
	}
}

// close reads the open frame to its end, which verifies it, once its plaintext is consumed.
func (f *tarFrameStream) close() error {
	var extra [1]byte
	for {
		n, err := f.data.Read(extra[:])
		if n != 0 {
			return fmt.Errorf("tar frame holds more than its content size, %w", compression.ErrCorrupt)
		}
		if err != nil {
			return err
		}
	}
}

// boundary reports whether the stream stands between frames.
func (f *tarFrameStream) boundary() bool { return f.data == nil }

// discard skips n plaintext bytes, passing over whole frames without decoding them.
func (f *tarFrameStream) discard(n uint64) error {
	for n > 0 {
		if f.data == nil {
			info, err := f.frames.Next()
			if err == io.EOF {
				return io.ErrUnexpectedEOF
			}
			if err != nil {
				return err
			}
			if info.Skippable || info.ContentSize <= n {
				if _, err := f.frames.Skip(); err != nil {
					return err
				}
				n -= min(n, info.ContentSize)
				continue
			}
			if f.data, err = f.frames.Plaintext(); err != nil {
				return err
			}
			f.left = info.ContentSize
		}
		skipped, err := io.CopyN(io.Discard, f, int64(min(n, f.left, math.MaxInt64)))
		n -= uint64(skipped)
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// end requires that no plaintext follows, through the end of the source.
func (f *tarFrameStream) end() error {
	var extra [1]byte
	for {
		n, err := f.Read(extra[:])
		if n != 0 {
			return errors.New("tar member frames continue past its locator end")
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// tarFrameDamage reports a compressed member's decode failure: damage to its content, unlike a
// medium error or a lane failure.
func tarFrameDamage(err error) bool {
	return !tape.IsMediumError(err) && !errors.Is(err, ErrReadUnavailable) &&
		(errors.Is(err, compression.ErrCorrupt) || errors.Is(err, compression.ErrTruncated))
}

// skipFrames walks whole frames from the record reader's offset to target without decoding them.
func skipFrames(r *tarRecordReader, target uint64) error {
	frames := compression.NewFrameReader(r)
	for r.offset < target {
		_, err := frames.Next()
		if err == io.EOF {
			return errors.New("tar locator lies beyond its Tape file's frames")
		}
		if err == nil {
			_, err = frames.Skip()
		}
		if err != nil {
			return err
		}
	}
	if r.offset != target {
		return errors.New("tar locator is not a frame boundary")
	}
	return nil
}

func tarExtensionSize(field []byte) (int, error) {
	// This transport envelope reads only the extension length; standard tar validates the header.
	if field[0]&0x80 != 0 {
		return 0, errors.New("unsupported tar extension size encoding")
	}
	size, err := strconv.ParseUint(strings.Trim(string(field), " \x00"), 8, 32)
	if err != nil || size > 1<<20 {
		return 0, errors.New("tar extension size exceeds metadata envelope")
	}
	return int(size), nil
}

func tarZeroBytes(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}

func finishTarMember(r *tarRecordReader, member *tarReadMember) error {
	if member.frames != nil {
		return finishTarFrames(member)
	}
	// A successful consumer Close requires complete payload and its observed zero padding.
	if r.offset > member.end {
		return errors.New("tar member cursor exceeds exclusive end")
	}
	if remaining := member.end - r.offset; remaining > 511 {
		return io.ErrUnexpectedEOF
	}
	padding := make([]byte, int(member.end-r.offset))
	if _, err := io.ReadFull(r, padding); err != nil {
		return err
	}
	if !tarZeroBytes(padding) {
		return errors.New("tar member padding is not zero")
	}
	return nil
}

// finishTarFrames reads a compressed member's zero padding and requires its frames to end at its
// locator's end.
func finishTarFrames(member *tarReadMember) error {
	padding := make([]byte, (member.header.Size+511)/512*512-member.header.Size)
	if _, err := io.ReadFull(member.frames, padding); err != nil {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	if !tarZeroBytes(padding) {
		return errors.New("tar member padding is not zero")
	}
	return member.frames.end()
}

var _ ReadSession = (*tarReadSession)(nil)

type tarReadSession struct {
	sessionInfo
	device            tarRecordDevice
	options           TarSessionOptions
	records           *tarRecordReader
	active            bool
	finalized         bool
	navigator         tarNavigator
	failed            error
	cursorLost        bool // a medium error left the physical cursor untrusted
	readOrderDisabled bool
	// damaged is the decode failure that left the cursor inside a compressed member's frames; the
	// record position stays trusted, but the next member is reached by its own locator.
	damaged error
}

// tarMemberError marks a medium error or a decode failure that fail recorded: it ended only its
// member, so the engine keeps admitting later members. Every lane-wide failure is returned unchanged.
func tarMemberError(err error) error {
	if !tape.IsMediumError(err) && !tarFrameDamage(err) {
		return err
	}
	return tarSettled(err)
}

// fail records a content-read failure. A medium error ends only its member and leaves the cursor
// untrusted, which also withdraws later cost estimates. A decode failure ends only its member and
// leaves the cursor inside its frames. Every other failure stops the lane.
func (s *tarReadSession) fail(err error) {
	switch {
	case tape.IsMediumError(err):
		s.cursorLost, s.readOrderDisabled = true, true
	case tarFrameDamage(err):
		s.damaged = err
	default:
		s.failed = err
	}
}

// newTarReadSession wraps a prepared Tape positioned at the first byte of options.TapeFile;
// construction performs no motion or data reads.
func newTarReadSession(device tarRecordDevice, options TarSessionOptions) (ReadSession, error) {
	// Preparation owns optional facts; detach them from the caller's mutable settings snapshot.
	info, err := checkTarOptions(device, options)
	if err != nil {
		return nil, err
	}
	if options.Offset%uint64(options.Mode.MaximumBytes) != 0 {
		return nil, errors.New("tar read requires a Tape file starting at a record boundary")
	}
	if options.ReadTiming != nil {
		options.ReadTiming = proto.Clone(options.ReadTiming).(*entity.TapeReadTiming)
	}

	// Counting the records and filemarks read or spaced over keeps this position known.
	s := &tarReadSession{sessionInfo: info, device: device, options: options, navigator: options.Navigator}
	s.records = s.recordReader(context.Background(), options.TapeFile, options.Offset)
	return s, nil
}

// recordReader starts at offset, the first byte of a record of file, with nothing retained.
func (s *tarReadSession) recordReader(ctx context.Context, file, offset uint64) *tarRecordReader {
	return &tarRecordReader{device: s.device, ctx: ctx, buffer: make([]byte, s.options.Mode.MaximumBytes),
		file: file, offset: offset, next: offset}
}

// restart rewinds to Tape file 0 at BOT, where the counted position starts.
func (s *tarReadSession) restart(ctx context.Context) error {
	if err := s.device.Rewind(ctx); err != nil {
		return errors.Join(ErrReadUnavailable, err)
	}
	s.records, s.damaged = s.recordReader(ctx, 0, 0), nil
	return nil
}

// seek positions the reader at offset of file. The retained or next record needs no motion; LOCATE
// is used when the navigator can address the record, otherwise SPACE over records.
func (s *tarReadSession) seek(ctx context.Context, file, offset uint64) error {
	object, within, known := entity.TarObject(file, offset, uint32(s.options.Mode.MaximumBytes))
	if !known {
		return errors.New("tar member locator exceeds the logical object range")
	}
	start := offset - uint64(within)

	// After a medium error neither the retained record nor the cursor is trusted.
	r := s.records
	current := !s.cursorLost && r.file == file && !r.boundary.Filemark && !r.boundary.EOD
	if current && r.retained && r.recordStart() == start {
		r.ctx, r.offset, r.pending = ctx, offset, r.buffer[within:]
		return nil
	}
	if current && r.next == start {
		return s.loadRecord(ctx, file, offset)
	}
	if s.navigator != nil && (s.navigator.AddressBits() == 64 || object <= math.MaxUint32) {
		if err := s.navigator.Locate(ctx, 0, object); err != nil {
			return errors.Join(ErrReadUnavailable, err)
		}
	} else if err := s.space(ctx, file, object); err != nil {
		return err
	}
	return s.loadRecord(ctx, file, offset)
}

// tarSpaceLimit is the largest count SPACE(6) carries in either direction.
const tarSpaceLimit = 0x7fffff

// space moves the device to object, the logical object of file that holds the next record to read,
// by SPACE over records. It starts from the tracked position, or from BOT after REWIND when the
// cursor is lost or file precedes the tracked Tape file. Inside one Tape file it spaces either way
// over records alone. Ahead, every filemark the drive stops at must be one before file, and the
// residuals must add up to exactly the records the offsets put between; any other stop or count
// disagrees with the locator and stops the lane.
func (s *tarReadSession) space(ctx context.Context, file, object uint64) error {
	from, at, known := s.records.position()
	if s.cursorLost || !known || file < from {
		if err := s.device.Rewind(ctx); err != nil {
			return errors.Join(ErrReadUnavailable, err)
		}
		from, at = 0, 0
	}
	if file == from && object < at {
		for back := at - object; back > 0; {
			count := min(back, tarSpaceLimit)
			if err := s.device.Space(ctx, 0, -int32(count)); err != nil {
				return errors.Join(ErrReadUnavailable, fmt.Errorf("tar SPACE back to the member failed, %w", err))
			}
			back -= count
		}
		return nil
	}

	// The filemarks before file and the records between remain to be spaced over.
	marks := file - from
	if object < at || object-at < marks {
		return errors.Join(ErrReadUnavailable, errors.New("tar member locator lies before its Tape file"))
	}
	records := object - at - marks
	for records > 0 || marks > 0 {
		// While a filemark remains, the drive must stop at it before spacing one record more than remain.
		want := records
		if marks > 0 {
			want++
		}
		count := int32(min(want, tarSpaceLimit))
		err := s.device.Space(ctx, 0, count)
		stop, boundary := err.(*tape.SpaceBoundary)
		switch {
		case err == nil && uint64(count) < want:
			records -= uint64(count)
		case err == nil && marks == 0:
			records = 0
		case boundary && stop.Filemark && marks > 0 && stop.Residual >= 1 && stop.Residual <= int64(count):
			records -= uint64(int64(count) - stop.Residual)
			marks--
		case err == nil:
			return errors.Join(ErrReadUnavailable, fmt.Errorf(
				"tar SPACE found no filemark where the member locator expects one, filemarks_left=%d records_left=%d", marks, records))
		case boundary:
			return errors.Join(ErrReadUnavailable, fmt.Errorf(
				"tar SPACE disagrees with the member locator, filemarks_left=%d records_left=%d, %w", marks, records, err))
		default:
			return errors.Join(ErrReadUnavailable, err)
		}
	}
	return nil
}

// loadRecord reads the record holding offset at the device cursor before accepting the in-record
// offset; the loaded record establishes a trusted cursor again.
func (s *tarReadSession) loadRecord(ctx context.Context, file, offset uint64) error {
	within := offset % uint64(s.options.Mode.MaximumBytes)
	s.records = s.recordReader(ctx, file, offset-within)
	err := s.records.readRecord()
	if errors.Is(err, io.EOF) {
		return errors.Join(ErrReadUnavailable, errors.New("tar member locator lies beyond its Tape file's records"))
	}
	if err != nil {
		return err
	}
	s.records.offset, s.records.pending = offset, s.records.buffer[within:]
	s.cursorLost = false
	return nil
}

func (s *tarReadSession) prepareRead(ctx context.Context, locator *entity.TarMetadata) (*readplan.State, error) {
	// Runtime uses exactly the action evaluated by the planner, when that action has a complete quote.
	// A lost cursor admits only positioning at the recorded offset.
	interval, ranged := s.readRange(locator)
	transition, known := s.evaluateRead(s.readState(), interval)
	if !ranged || !known || s.cursorLost || s.damaged != nil {
		return nil, s.seek(ctx, locator.TapeFile, locator.OffsetBytes)
	}
	within := uint64(interval.Start.OffsetBytes)
	switch transition.Method {
	case readplan.MethodCache:
		r := s.records
		if !r.retained || r.recordStart() != locator.OffsetBytes-within {
			return nil, errors.New("tar header differs from retained record")
		}
		r.ctx, r.offset, r.pending = ctx, locator.OffsetBytes, r.buffer[within:]
	case readplan.MethodContinue:
		if err := s.continueRead(ctx, locator.TapeFile); err != nil {
			return nil, err
		}
	case readplan.MethodSeek:
		if err := s.navigator.Locate(ctx, 0, interval.Start.LogicalObject); err != nil {
			return nil, errors.Join(ErrReadUnavailable, err)
		}
		if err := s.loadRecord(ctx, locator.TapeFile, locator.OffsetBytes); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("tar read action is unavailable")
	}
	return &transition.Next, nil
}

// continueRead reads on to the first record of file as a planned continued read is priced: the
// records and filemarks between are read and discarded without parsing them.
func (s *tarReadSession) continueRead(ctx context.Context, file uint64) error {
	s.records.ctx = ctx
	for s.records.file < file {
		if err := s.records.drain(); err != nil {
			return err
		}
		if !s.records.boundary.Filemark {
			return errors.Join(ErrReadUnavailable, errors.New("tar read reached end of data before the selected Tape file"))
		}
		s.records = s.recordReader(ctx, s.records.file+1, s.records.next)
	}
	return nil
}

func (s *tarReadSession) Source(request ReadRequest) (SourceRef, error) {
	if s.finalized {
		return SourceRef{}, errors.New("tar read session is finalized")
	}
	if _, err := tarLocator(request); err != nil {
		return SourceRef{}, err
	}
	return SourceRef{Content: &tarContentSource{session: s, request: request}}, nil
}

type tarContentSource struct {
	session *tarReadSession
	request ReadRequest
}

func (source *tarContentSource) Open(ctx context.Context) (file fs.File, openErr error) {
	// A selected read reuses the forward cursor and proves every skipped member boundary.
	s := source.session
	if s.failed != nil {
		return nil, errors.Join(ErrReadUnavailable, s.failed)
	}
	if s.active || s.finalized {
		return nil, errors.New("tar source lane is unavailable")
	}
	defer func() {
		if openErr != nil {
			s.fail(openErr)
			openErr = tarMemberError(openErr)
		}
	}()

	// Resolve the selected member against the current physical cursor and frozen locator.
	locator, err := tarLocator(source.request)
	if err != nil {
		return nil, err
	}
	reader, err := source.open(ctx, locator)
	if err != nil {
		return nil, err
	}
	return reader, nil
}

// open positions the lane at the selected member and parses its header. A medium error in an
// earlier member or Tape file, before the selected header was read, leaves the selected member
// unread, so open tries once more: the lost cursor admits only LOCATE, or SPACE from BOT, to the
// record holding the selected header, which reads no earlier member.
func (source *tarContentSource) open(ctx context.Context, locator *entity.TarMetadata) (*tarContentReader, error) {
	s := source.session
	relocateAfter := func(err error) (*tarContentReader, error) {
		s.fail(err)
		return source.open(ctx, locator)
	}
	prediction, err := s.prepareRead(ctx, locator)
	if err != nil {
		// Positioning reads the selected file's record first; only a continued read stops in an earlier
		// file, whose medium error belongs to no selected member.
		if s.records.file < locator.TapeFile && tape.IsMediumError(err) {
			return relocateAfter(err)
		}
		return nil, err
	}

	// Positioning settles where a decode failure left the cursor.
	s.damaged = nil

	// Skipped members must settle their real padding before the selected source can open; a compressed
	// Tape file's are passed over frame by frame.
	for {
		s.records.ctx = ctx
		start := s.records.offset
		framed, err := s.records.framed()
		if err == nil && framed {
			return source.openFrames(locator, prediction, relocateAfter)
		}
		var member *tarReadMember
		if err == nil {
			member, err = nextTarMember(s.records)
		}
		if err != nil {
			if start < locator.OffsetBytes && tape.IsMediumError(err) {
				return relocateAfter(err)
			}
			return nil, err
		}
		if member.start == locator.OffsetBytes {
			if member.header.Name != source.request.Path {
				return nil, errors.New("tar locator/header path mismatch")
			}
			if member.end != locator.EndOffsetBytes {
				return nil, errors.New("tar member end differs from locator")
			}
			s.active = true
			return &tarContentReader{session: s, member: member, prediction: prediction, locator: locator}, nil
		}
		if member.start > locator.OffsetBytes {
			return nil, errors.New("tar locator is not a header-chain boundary")
		}
		if _, err := io.Copy(io.Discard, member.reader); err != nil {
			if tape.IsMediumError(err) {
				return relocateAfter(err)
			}
			return nil, err
		}
		if err := finishTarMember(s.records, member); err != nil {
			if tape.IsMediumError(err) {
				return relocateAfter(err)
			}
			return nil, err
		}
	}
}

// openFrames opens the selected member of a compressed Tape file, first walking the frames of any
// member before it. A medium error or damage in those frames positions at the selected member instead.
func (source *tarContentSource) openFrames(locator *entity.TarMetadata, prediction *readplan.State,
	relocateAfter func(error) (*tarContentReader, error),
) (*tarContentReader, error) {
	s := source.session
	if s.records.offset < locator.OffsetBytes {
		if err := skipFrames(s.records, locator.OffsetBytes); err != nil {
			if tape.IsMediumError(err) || tarFrameDamage(err) {
				return relocateAfter(err)
			}
			return nil, err
		}
	}
	if s.records.offset != locator.OffsetBytes {
		return nil, errors.New("tar locator is not a header-chain boundary")
	}
	member, err := openTarFrames(s.records, locator.EndOffsetBytes)
	if err != nil {
		return nil, err
	}
	if member.header.Name != source.request.Path {
		return nil, errors.New("tar locator/header path mismatch")
	}
	s.active = true
	return &tarContentReader{session: s, member: member, prediction: prediction, locator: locator}, nil
}

type tarContentReader struct {
	session    *tarReadSession
	member     *tarReadMember
	read       int64
	closed     bool
	prediction *readplan.State
	locator    *entity.TarMetadata
}

func (r *tarContentReader) Stat() (fs.FileInfo, error) { return r.member.header.FileInfo(), nil }

func (r *tarContentReader) Xattrs() (map[string][]byte, error) { return r.member.xattrs, nil }

func (r *tarContentReader) Read(data []byte) (int, error) {
	if r.closed {
		return 0, errors.New("tar member reader is closed")
	}
	if r.session.failed != nil {
		return 0, r.session.failed
	}
	n, err := r.member.reader.Read(data)
	r.read += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		r.session.fail(err)
		err = tarMemberError(err)
	}
	return n, err
}

func (r *tarContentReader) Close() error {
	if r.closed {
		return errors.New("tar member Close called twice")
	}
	// Failed payload/padding never admits another source or acknowledges an estimated end. A medium
	// error ends only this member; the record reader retains it for this Close.
	r.closed = true
	r.session.active = false
	if r.session.failed != nil {
		return r.session.failed
	}
	if r.session.cursorLost {
		return tarMemberError(r.session.records.err)
	}
	if r.session.damaged != nil {
		return tarSettled(r.session.damaged)
	}
	if r.read != r.member.header.Size {
		r.session.failed = io.ErrUnexpectedEOF
		return r.session.failed
	}
	if err := finishTarMember(r.session.records, r.member); err != nil {
		r.session.fail(err)
		return tarMemberError(err)
	}

	// A safe difference from predicted record consumption withdraws only later cost estimates.
	r.session.finishReadOrder(r.locator, r.prediction)
	return nil
}

// OrderKey is empty: a tar copy is ordered by the position its record stores.
func (s *tarReadSession) OrderKey(ReadRequest) ([]byte, error) { return nil, nil }

// Finalize releases the Tape; tar leaves no captured Index.
func (s *tarReadSession) Finalize(ctx context.Context, cause error) (FinalInventory, error) {
	if s.finalized {
		return nil, errors.New("tar read session finalized twice")
	}
	s.finalized = true
	return nil, s.options.Release(ctx)
}

func (s *tarReadSession) WalkInventory(ctx context.Context, emit func(*InventoryEntry) error) (inventoryErr error) {
	// A complete fresh inventory counts bytes from BOT and includes every physical file.
	if s.failed != nil {
		return errors.Join(ErrReadUnavailable, s.failed)
	}
	defer func() {
		if inventoryErr != nil {
			s.failed = inventoryErr
		}
	}()
	if s.active || s.finalized {
		return errors.New("tar inventory lane is unavailable")
	}
	if err := s.restart(ctx); err != nil {
		return err
	}

	// Hold back one complete member: a following void marker of the same name drops both.
	var held *InventoryEntry
	take := func(member *tarReadMember, entry *InventoryEntry) error {
		if _, void := member.header.PAXRecords[tarVoidRecord]; void {
			if held == nil || member.header.Size != 0 || held.Path != member.header.Name {
				return errors.New("tar void marker does not follow its member")
			}
			held = nil
			return nil
		}
		if held != nil {
			if err := emit(held); err != nil {
				return err
			}
		}
		held = entry
		return nil
	}
	for {
		// A Tape file's first member shows whether it is compressed.
		fileStart := s.records.next
		framed, err := s.records.framed()
		if err == nil && framed {
			err = s.inventoryFrames(take)
		} else if err == nil {
			err = s.inventoryMembers(take)
		}
		if err != nil {
			return err
		}
		if s.records.boundary.EOD && s.records.next != fileStart {
			return errors.New("tar recorded tail has no terminating filemark")
		}
		if held != nil {
			if err := emit(held); err != nil {
				return err
			}
			held = nil
		}
		if s.records.boundary.EOD {
			return nil
		}
		if s.records.file == math.MaxUint64 {
			return errors.New("tar Tape file ordinal overflow")
		}
		s.records = s.recordReader(ctx, s.records.file+1, s.records.next)
	}
}

// inventoryMembers passes a plain Tape file's members to take through its boundary. Only a readable
// incomplete tail ending at a clean filemark may be omitted.
func (s *tarReadSession) inventoryMembers(take func(*tarReadMember, *InventoryEntry) error) error {
	for {
		member, err := nextTarMember(s.records)
		if err == nil {
			_, err = io.Copy(io.Discard, member.reader)
			if err == nil {
				err = finishTarMember(s.records, member)
			}
			if err == nil {
				entry := &InventoryEntry{Path: member.header.Name, Info: member.header.FileInfo(),
					Storage: tarStorage(s.records.file, member.start, member.end)}
				if err := take(member, entry); err != nil {
					return err
				}
				continue
			}
		}
		if s.records.err != nil {
			return s.records.err
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		if !s.records.boundary.Filemark && !s.records.boundary.EOD {
			return s.consumeTrailer()
		}
		return nil
	}
}

// inventoryFrames passes a compressed Tape file's members to take through its boundary, with each
// member's frame extent and stored size. It decodes the frames holding header chains and passes
// over content frames undecoded. Only a readable incomplete tail ending at a clean filemark may be
// omitted.
func (s *tarReadSession) inventoryFrames(take func(*tarReadMember, *InventoryEntry) error) error {
	frames := newTarFrameStream(s.records)
	for {
		start := s.records.offset
		member, err := parseTarMember(frames)
		if err == nil {
			err = frames.discard(uint64((member.header.Size + 511) / 512 * 512))
			if err == nil && !frames.boundary() {
				return errors.New("tar member does not end at a frame boundary")
			}
			if err == nil {
				end := s.records.offset
				stored := int64(end - start)
				storage := tarStorage(s.records.file, start, end)
				storage.Metadata.Compression = string(frames.algorithm)
				entry := &InventoryEntry{Path: member.header.Name, Info: member.header.FileInfo(),
					Storage: storage, StoredSize: &stored}
				if err := take(member, entry); err != nil {
					return err
				}
				continue
			}
		}
		if s.records.err != nil {
			return s.records.err
		}
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		if !s.records.boundary.Filemark && !s.records.boundary.EOD {
			// After the end blocks only padding frames may follow.
			if err := frames.end(); err != nil {
				return errors.Join(errors.New("tar data follows archive terminator"), err)
			}
		}
		return nil
	}
}

func (s *tarReadSession) consumeTrailer() error {
	// Legal fixed-record padding is zero; terminator completion still requires a physical filemark.
	var data [4096]byte
	for {
		n, err := s.records.Read(data[:])
		if !tarZeroBytes(data[:n]) {
			return errors.New("tar data follows archive terminator")
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
