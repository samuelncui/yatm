package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

// tarRecordReader reads one Tape file's full records. Its byte offsets count from the beginning of
// partition zero: offset is the next byte returned to the consumer and next is the first byte of the
// next record the device returns. A retained record is the one ending at next; the buffer behind the Tape
// lends it until the next one is read.
type tarRecordReader struct {
	source             *recordAhead
	ctx                context.Context
	recordBytes        int
	record, pending    []byte // the retained record, and what is unread of it
	file, offset, next uint64
	boundary           tape.RecordResult
	err                error
}

func (r *tarRecordReader) readRecord() error {
	// Keep the complete current record for later members, including headers already consumed.
	r.record, r.pending = nil, nil
	record, result, err := r.source.next(r.ctx)
	if err != nil {
		// A current medium error is the member's own failure; every other device failure stops the lane.
		r.err = err
		if !tape.IsMediumError(err) {
			r.err = errors.Join(ErrReadUnavailable, err)
		}
		return r.err
	}
	if !result.AcceptedKnown || result.Bytes < 0 || result.Bytes > r.recordBytes {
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
	if result.Bytes != r.recordBytes {
		r.err = errors.Join(ErrReadUnavailable, errors.New("tar record is shorter than the recorded record bytes"))
		return r.err
	}
	if r.next > math.MaxUint64-uint64(result.Bytes) {
		r.err = errors.Join(ErrReadUnavailable, errors.New("tar read byte offset overflow"))
		return r.err
	}
	r.next += uint64(result.Bytes)
	r.record, r.pending = record, record
	return nil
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
func (r *tarRecordReader) recordStart() uint64 { return r.next - uint64(r.recordBytes) }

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
	object, _, known = entity.TarObject(file, r.next, uint32(r.recordBytes))
	return file, object, known
}

// nextObject returns the logical object the device returns next, past a filemark already read.
func (r *tarRecordReader) nextObject() (uint64, bool) {
	_, object, known := r.position()
	return object, known
}

func (r *tarRecordReader) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if err := r.fill(); err != nil {
		return 0, err
	}
	n := copy(data, r.pending)
	return n, r.pass(n)
}

// Discard passes over n bytes without copying them.
func (r *tarRecordReader) Discard(n int64) (passed int64, err error) {
	for passed < n {
		if err := r.fill(); err != nil {
			return passed, err
		}
		part := min(n-passed, int64(len(r.pending)))
		if err := r.pass(int(part)); err != nil {
			return passed, err
		}
		passed += part
	}
	return passed, nil
}

// fill reads the next record once the retained one is consumed. A filemark/EOD is a physical boundary; actual
// read errors retain their original cause.
func (r *tarRecordReader) fill() error {
	switch {
	case len(r.pending) > 0:
		return nil
	case r.err != nil:
		return r.err
	case r.boundary.Filemark || r.boundary.EOD:
		return io.EOF
	}
	return r.readRecord()
}

// pass advances only over consumed bytes; retained suffixes do not advance the device object again.
func (r *tarRecordReader) pass(n int) error {
	if r.offset > math.MaxUint64-uint64(n) {
		r.err = errors.New("tar read byte offset overflow")
		return r.err
	}
	r.pending = r.pending[n:]
	r.offset += uint64(n)
	return nil
}

// skipTo reads on to offset of the same Tape file without parsing the bytes between.
func (r *tarRecordReader) skipTo(offset uint64) error {
	if r.offset > offset {
		return errors.New("tar member locator lies before the read position")
	}
	for r.offset < offset {
		_, err := r.Discard(int64(min(offset-r.offset, math.MaxInt64)))
		if errors.Is(err, io.EOF) {
			return errors.Join(ErrReadUnavailable, errTarNoRecord)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errTarNoRecord reports a locator whose Tape file ends before it.
var errTarNoRecord = errors.New("tar member locator lies beyond its Tape file's records")

// tarFrameDamage reports a member whose frames fail to decode or verify: damage to its content, unlike a
// medium error or a lane failure.
func tarFrameDamage(err error) bool {
	return !tape.IsMediumError(err) && !errors.Is(err, ErrReadUnavailable) &&
		(errors.Is(err, compression.ErrCorrupt) || errors.Is(err, compression.ErrTruncated))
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
	ahead             *recordAhead // stands between the Session and the device
	failed            error
	cursorLost        bool // a medium error left the physical cursor untrusted
	readOrderDisabled bool
	// damaged is the decode failure that left the cursor inside a member's frames; the record position
	// stays trusted, but the next member is reached by its own locator.
	damaged error
}

// fail records a content-read failure and returns it as the engine receives it. A medium error ends only
// its member and leaves the cursor untrusted, which also withdraws later cost estimates. A decode failure
// ends only its member and leaves the cursor inside its frames. Both are marked so that the engine keeps
// admitting later members. Every other failure stops the lane unchanged.
func (s *tarReadSession) fail(err error) error {
	// Passing over a damaged frame can meet a device failure that the damage hides. A lost cursor's reader
	// still holds the failure that lost it.
	if s.records.err != nil && !s.cursorLost && !errors.Is(err, s.records.err) {
		err = errors.Join(err, s.records.err)
	}
	switch {
	case tape.IsMediumError(err):
		s.cursorLost, s.readOrderDisabled = true, true
	case tarFrameDamage(err):
		s.damaged = err
	default:
		s.failed = err
		return err
	}
	return tarSettled(err)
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
	ahead := newRecordAhead(device, options.Navigator, options.Mode.MaximumBytes, options.Buffer)
	s := &tarReadSession{sessionInfo: info, device: ahead, ahead: ahead, options: options}
	s.Caps.Buffered = true
	if options.Navigator != nil {
		s.navigator = ahead
	}
	s.records = s.recordReader(context.Background(), options.TapeFile, options.Offset)
	return s, nil
}

// recordReader starts at offset, the first byte of a record of file, with nothing retained.
func (s *tarReadSession) recordReader(ctx context.Context, file, offset uint64) *tarRecordReader {
	return &tarRecordReader{source: s.ahead, ctx: ctx, recordBytes: s.options.Mode.MaximumBytes, file: file, offset: offset, next: offset}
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
	if current && r.record != nil && r.recordStart() == start {
		r.ctx, r.offset, r.pending = ctx, offset, r.record[within:]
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

const (
	// tarSpaceLimit is the largest count SPACE(6) carries in either direction.
	tarSpaceLimit = 0x7fffff
	// spaceRecords and spaceFilemarks are what SPACE counts.
	spaceRecords, spaceFilemarks = 0, 1
)

// space moves the device to object, the logical object of file that holds the next record to read,
// by SPACE over records. It starts from the tracked position, or from BOT after REWIND when the
// cursor is lost or file precedes the tracked Tape file. Inside one Tape file it spaces either way
// over records alone. Ahead, every filemark the drive stops at must be one before file, and the
// residuals must add up to exactly the records the offsets put between; any other stop or count
// disagrees with the locator and stops the lane.
func (s *tarReadSession) space(ctx context.Context, file, object uint64) error {
	settled, err := s.ahead.settle(ctx)
	if err != nil {
		return errors.Join(ErrReadUnavailable, err)
	}
	s.cursorLost = s.cursorLost || !settled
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
			if err := s.device.Space(ctx, spaceRecords, -int32(count)); err != nil {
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
		err := s.device.Space(ctx, spaceRecords, count)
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
		return errors.Join(ErrReadUnavailable, errTarNoRecord)
	}
	if err != nil {
		return err
	}
	s.records.offset, s.records.pending = offset, s.records.record[within:]
	s.cursorLost = false
	return nil
}

func (s *tarReadSession) prepareRead(ctx context.Context, locator tarExtent) (*readplan.State, error) {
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
		if r.record == nil || r.recordStart() != locator.OffsetBytes-within {
			return nil, errors.New("tar header differs from retained record")
		}
		r.ctx, r.offset, r.pending = ctx, locator.OffsetBytes, r.record[within:]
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
	locator, err := tarLocator(request)
	if err != nil {
		return SourceRef{}, err
	}
	if locator.ObjectPath != "" {
		return SourceRef{}, errors.New("tar locator names a data object, which a tar Tape does not hold")
	}
	return SourceRef{Content: &tarContentSource{session: s, request: request}}, nil
}

type tarContentSource struct {
	session *tarReadSession
	request ReadRequest
}

func (source *tarContentSource) Open(ctx context.Context) (file fs.File, openErr error) {
	// A selected read reuses the forward cursor when it already reaches the member.
	s := source.session
	if err := s.laneFree(); err != nil {
		return nil, err
	}
	defer func() {
		if openErr != nil {
			openErr = s.fail(openErr)
		}
	}()

	// Resolve the selected member against the current physical cursor and frozen locator.
	locator, err := tarLocator(source.request)
	if err != nil {
		return nil, err
	}
	prediction, err := s.reach(ctx, locator)
	if err != nil {
		return nil, err
	}

	// The member's own header must name the path its record holds.
	member, err := framedtar.OpenMember(s.records, locator.stored)
	if err != nil {
		return nil, err
	}
	if member.Header().Name != source.request.Path {
		// The checksum of its first frame tells whether the name itself is damaged.
		if _, err := io.CopyN(io.Discard, member, compression.MaxFrameBytes); err != nil && err != io.EOF {
			return nil, err
		}
		return nil, errors.New("tar locator/header path mismatch")
	}
	s.active = true
	return &tarContentReader{session: s, member: member, prediction: prediction, locator: locator}, nil
}

// laneFree reports why the lane can take no read now.
func (s *tarReadSession) laneFree() error {
	if s.failed != nil {
		return errors.Join(ErrReadUnavailable, s.failed)
	}
	if s.active || s.finalized {
		return errors.New("tar source lane is unavailable")
	}
	return nil
}

// OpenObject reads the records of a Tape file from one byte up to its filemark.
func (s *tarReadSession) OpenObject(ctx context.Context, place *entity.SeriesPlace, offset uint64) (io.ReadCloser, error) {
	file, ok := place.GetPlace().(*entity.SeriesPlace_TapeFile)
	if !ok {
		return nil, fmt.Errorf("a tar Tape holds no object at %v", place)
	}
	if err := s.laneFree(); err != nil {
		return nil, err
	}

	// A Tape file that ends before the byte leaves the cursor known.
	err := s.seek(ctx, file.TapeFile, place.OffsetBytes+offset)
	if errors.Is(err, errTarNoRecord) {
		return nil, fmt.Errorf("Tape file %d holds no byte %d, %w", file.TapeFile, offset, fs.ErrNotExist)
	}
	if err != nil {
		return nil, s.fail(err)
	}
	s.damaged, s.active = nil, true
	return &tarObjectReader{session: s}, nil
}

// tarObjectReader reads the records of one Tape file without interpreting them.
type tarObjectReader struct{ session *tarReadSession }

func (r *tarObjectReader) Read(p []byte) (int, error) {
	n, err := r.session.records.Read(p)
	if err != nil && err != io.EOF {
		err = r.session.fail(err)
	}
	return n, err
}

// Close frees the lane; the next read positions from the counted cursor.
func (r *tarObjectReader) Close() error {
	r.session.active = false
	return nil
}

// reach positions the lane at the member's first byte. A medium error in a record before the one that
// holds that byte leaves the member unread, so reach tries once more: the lost cursor admits only
// LOCATE, or SPACE from BOT, to that record, which reads no earlier one.
func (s *tarReadSession) reach(ctx context.Context, locator tarExtent) (*readplan.State, error) {
	prediction, err := s.prepareRead(ctx, locator)
	if err != nil && s.records.file >= locator.TapeFile {
		// Positioning reads the member's own record first; only a continued read stops in an earlier file.
		return nil, err
	}
	if err == nil {
		// Positioning settles where a decode failure left the cursor; a continued read still passes over the
		// bytes before the member.
		s.damaged, s.records.ctx = nil, ctx
		err = s.records.skipTo(locator.OffsetBytes)
	}
	if err == nil || !tape.IsMediumError(err) {
		return prediction, err
	}
	_ = s.fail(err)
	return s.reach(ctx, locator)
}

type tarContentReader struct {
	session    *tarReadSession
	member     *framedtar.MemberReader
	read       int64
	closed     bool
	prediction *readplan.State
	locator    tarExtent
}

func (r *tarContentReader) Stat() (fs.FileInfo, error) { return r.member.Header().Info, nil }

func (r *tarContentReader) Xattrs() (map[string][]byte, error) { return r.member.Header().Xattrs, nil }

func (r *tarContentReader) Read(data []byte) (int, error) {
	if r.closed {
		return 0, errors.New("tar member reader is closed")
	}
	if r.session.failed != nil {
		return 0, r.session.failed
	}
	n, err := r.member.Read(data)
	r.read += int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		err = r.session.fail(err)
	}
	return n, err
}

func (r *tarContentReader) Close() error {
	if r.closed {
		return errors.New("tar member Close called twice")
	}
	// Failed content or a failed trailer never admits another source or acknowledges an estimated end. A
	// medium error ends only this member; the record reader retains it for this Close.
	r.closed = true
	r.session.active = false
	if r.session.failed != nil {
		return r.session.failed
	}
	if r.session.cursorLost {
		return tarSettled(r.session.records.err)
	}
	if r.session.damaged != nil {
		return tarSettled(r.session.damaged)
	}
	if r.read != r.member.Header().Info.Size() {
		r.session.failed = io.ErrUnexpectedEOF
		return r.session.failed
	}

	// The member counts as read once its trailer and last frame verify. Archive never records a voided one.
	trailer, err := r.member.Trailer()
	if err == nil && trailer.Void {
		err = errors.New("tar locator addresses a voided member")
	}
	if err != nil {
		return r.session.fail(err)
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
	s.ahead.stop()
	return nil, s.options.Release(ctx)
}

func (s *tarReadSession) WalkInventory(ctx context.Context, content func(read int), emit func(*InventoryEntry) error) (inventoryErr error) {
	// A complete fresh inventory counts bytes from BOT and includes every physical file; only the record of a
	// Media series member says which Tape files are its data.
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
	if series := s.Descriptor.Profile.GetSeries(); series != nil {
		return s.walkDataObjects(ctx, series.DataObjects, content, emit)
	}
	if err := s.restart(ctx); err != nil {
		return err
	}
	for skip := 0; ; {
		// Only a readable incomplete tail ending at a clean filemark may be omitted.
		start := s.records.next
		var err error
		switch {
		case skip > 0:
			skip--
			err = s.skipTapeFile(ctx)
		case s.records.file == 0:
			skip, err = s.walkFirstTapeFile(ctx, content, emit)
		default:
			err = s.walkTapeFile(content, emit)
		}
		if err != nil {
			return err
		}
		if s.records.boundary.EOD {
			if s.records.next != start {
				return errTarOpenTail
			}
			return nil
		}
		if s.records.file == math.MaxUint64 {
			return errors.New("tar Tape file ordinal overflow")
		}
		s.records = s.recordReader(ctx, s.records.file+1, s.records.next)
	}
}

// errTarOpenTail reports a Tape file without the filemark that ends it.
var errTarOpenTail = usertext.With(errors.New("tar recorded tail has no terminating filemark"), "The last write to this Tape did not finish. Use another copy of the missing files.")

// walkDataObjects lists the recorded data Tape files of a Media series member. What lies between them
// was never recorded and has no parity, so it holds no copies.
func (s *tarReadSession) walkDataObjects(
	ctx context.Context, objects []*entity.SeriesDataObject, content func(read int), emit func(*InventoryEntry) error,
) error {
	for _, object := range objects {
		if err := s.seek(ctx, object.Place.GetTapeFile(), object.Place.GetOffsetBytes()); err != nil {
			return err
		}
		if err := s.walkTapeFile(content, emit); err != nil {
			return err
		}
		if s.records.boundary.EOD {
			return errTarOpenTail
		}
	}
	return nil
}

// walkFirstTapeFile walks Tape file 0. When that is the Media header of this Tape, as on a member
// without a record, it lists nothing and returns how many Tape files of parity shards follow.
func (s *tarReadSession) walkFirstTapeFile(ctx context.Context, content func(read int), emit func(*InventoryEntry) error) (parity int, err error) {
	// A Media header is alone in its Tape file.
	var alone *InventoryEntry
	first := true
	if err := s.walkTapeFile(content, func(entry *InventoryEntry) error {
		if first && entry.Path == seriesHeaderName {
			first, alone = false, entry
			return nil
		}
		first = false
		if held := alone; held != nil {
			alone = nil
			if err := emit(held); err != nil {
				return err
			}
		}
		return emit(entry)
	}); err != nil || alone == nil {
		return 0, err
	}

	// Its content tells whether it is one. Anything else that reads well, a copy of another Media's included,
	// is a file of the user.
	if alone.Err != nil {
		return 0, fmt.Errorf("the Media header is damaged, %w", alone.Err)
	}
	header, err := readMediaHeader(ctx, s, &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{}})
	if err != nil && !IsDecodeFailure(err) {
		return 0, err
	}
	if err := s.records.drain(); err != nil {
		return 0, err
	}
	if namesMedia(header, s.Descriptor) {
		return len(header.ParityShards), nil
	}
	return 0, emit(alone)
}

// skipTapeFile spaces over the records of the Tape file the reader stands before, and its filemark,
// counting the bytes that lie before the next one.
func (s *tarReadSession) skipTapeFile(ctx context.Context) error {
	for r := s.records; ; {
		err := s.device.Space(ctx, spaceRecords, tarSpaceLimit)
		stop, boundary := err.(*tape.SpaceBoundary)
		if err != nil && (!boundary || stop.Residual < 1 || stop.Residual > tarSpaceLimit) {
			return errors.Join(ErrReadUnavailable, fmt.Errorf("tar SPACE over a parity shard failed, %w", err))
		}
		records := uint64(tarSpaceLimit)
		if boundary {
			records -= uint64(stop.Residual)
		}
		r.next += records * uint64(r.recordBytes)
		if boundary {
			r.offset, r.boundary = r.next, tape.RecordResult{AcceptedKnown: true, Filemark: stop.Filemark, EOD: !stop.Filemark}
			return nil
		}
	}
}

// walkTapeFile passes the complete members of the Tape file the reader stands before to emit, voided
// ones excepted, and reads it through its boundary.
func (s *tarReadSession) walkTapeFile(content func(read int), emit func(*InventoryEntry) error) error {
	file, start := s.records.file, s.records.offset
	_, err := framedtar.Walk(s.records, content, func(member *framedtar.WalkedMember) error {
		return yieldMember(member, func(offset uint64) *entity.StoragePosition { return tarStorage(file, start+offset) }, emit)
	})
	if s.records.err != nil {
		return s.records.err
	}
	return err
}
