package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
)

// objectWriter writes the bytes of one tar object to its place on a Media, such as a Tape file, without
// knowing the members in them. Write and Release run on the output goroutine of the packing Session's
// codec, Position and Offset anywhere, and the other methods on the Session's lane, Finish once the
// codec has stopped.
type objectWriter interface {
	// Begin checks where the object starts before its first byte. Later calls return the first outcome.
	Begin(ctx context.Context) error
	// Reserve admits a member that occupies at most bytes; it returns an error wrapping ErrTargetNoSpace
	// when they do not fit beside the object's end.
	Reserve(bytes uint64) error
	// Release returns the bytes a member did not occupy of its reservation.
	Release(bytes uint64)
	// Unit is what the object is written in: Write takes a whole number of units.
	Unit() int
	// Write appends p to the object and returns how much of it the Media accepted. Its first error is final:
	// the object takes nothing more.
	Write(ctx context.Context, p []byte) (int, error)
	// Full reports whether err says nothing but that the Media has no space, which leaves the object to
	// be completed.
	Full(err error) bool
	// Finish ends the object after the last Write; complete reports that all of it was accepted, its end
	// blocks included, and keep that it holds something worth keeping: a Media with files removes any other
	// object. It returns the bytes from the object's start the Media accepted and what stopped the object,
	// if anything. With an error nothing of the object is confirmed.
	Finish(ctx context.Context, complete, keep bool) (accepted uint64, stop, err error)
	// Place returns where the object lies on its Media.
	Place() *entity.SeriesPlace
	// Position returns the storage position of a member that starts offset bytes into the object.
	Position(offset uint64) *entity.StoragePosition
	// Offset is the inverse of Position and refuses a position outside the object.
	Offset(position *entity.StoragePosition) (uint64, error)
}

var _ objectWriter = (*tapeObject)(nil)

// tapeObject writes one Tape file: full records from start, the byte offset of its first byte from the
// beginning of partition zero, and the closing filemark.
type tapeObject struct {
	device    tarRecordDevice
	navigator tarNavigator
	mode      tape.RecordMode
	logger    *logrus.Logger
	capacity  *tarCapacityBudget
	file      uint64
	start     uint64
	// accepted is the end of the records the drive accepted, counted like start.
	accepted uint64
	// begun and beginErr hold the outcome of Begin; positionChecked reports a reported start position that
	// the completion check compares against.
	begun, positionChecked bool
	beginErr               error
	// admitted reports that a member was reserved, so the Tape file needs its closing filemark.
	admitted bool
	// stop is what ended the Tape file early, and unusable the failure that withholds publication.
	stop, unusable error
}

// newTapeObject takes a prepared, exclusively owned Tape file whose end blocks occupy at most endBytes.
func newTapeObject(device tarRecordDevice, options TarSessionOptions, endBytes uint64) (*tapeObject, error) {
	recordBytes := options.Mode.MaximumBytes
	capacity, err := newTarCapacityBudget(options.Capacity, tapeClosure(recordBytes, endBytes))
	if err != nil {
		return nil, err
	}
	o := &tapeObject{device: device, navigator: options.Navigator, mode: options.Mode, logger: options.Logger, capacity: capacity,
		file: options.TapeFile, start: options.Offset, accepted: options.Offset}
	if o.logger == nil {
		o.logger = logrus.New()
	}
	capacity.start()
	return o, nil
}

// tapeClosure returns the most bytes the end of a Tape file occupies: the end blocks and the frame that
// fills the last record, which may run through one more full record.
func tapeClosure(recordBytes int, endBytes uint64) uint64 {
	return endBytes + uint64(recordBytes) + compression.MinPaddingBytes - 1
}

// next returns the object of the following Tape file, once Finish has ended this one with everything
// accepted. Both share one capacity budget.
func (o *tapeObject) next(endBytes uint64) *tapeObject {
	o.capacity.next(tapeClosure(o.mode.MaximumBytes, endBytes))
	o.capacity.start()
	return &tapeObject{device: o.device, navigator: o.navigator, mode: o.mode, logger: o.logger, capacity: o.capacity,
		file: o.file + 1, start: o.accepted, accepted: o.accepted}
}

func (o *tapeObject) Place() *entity.SeriesPlace {
	return &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: o.file}, OffsetBytes: o.start}
}

func (o *tapeObject) Position(offset uint64) *entity.StoragePosition {
	return tarStorage(o.file, o.start+offset)
}

func (o *tapeObject) Offset(position *entity.StoragePosition) (uint64, error) {
	locator := position.GetMetadata().GetTar()
	if locator == nil {
		return 0, errors.New("tar staged member storage is missing")
	}
	if locator.TapeFile != o.file || locator.OffsetBytes < o.start || !bytes.Equal(position.Order, entity.TarStorageOrder(locator)) {
		return 0, errors.New("tar staged member storage differs from the completed Tape file")
	}
	return locator.OffsetBytes - o.start, nil
}

func (o *tapeObject) Reserve(bytes uint64) error {
	if err := o.capacity.reserve(bytes); err != nil {
		return err
	}
	o.admitted = true
	return nil
}

// Release keeps the conservative debit when the budget refuses it.
func (o *tapeObject) Release(bytes uint64) { _ = o.capacity.release(bytes) }

func (o *tapeObject) Full(err error) bool { return tarCapacityStop(err, o.mode) }

// Unit is one record.
func (o *tapeObject) Unit() int { return o.mode.MaximumBytes }

// Write writes the records in data, which members share.
func (o *tapeObject) Write(ctx context.Context, data []byte) (int, error) {
	before := o.accepted
	for ; len(data) > 0 && o.stop == nil; data = data[o.Unit():] {
		if err := ctx.Err(); err != nil {
			_ = o.fail(err, true)
			break
		}
		_ = o.writeRecord(ctx, data[:o.Unit()])
	}
	return int(o.accepted - before), o.stop
}

// fail stops the Tape file. Unless the accepted boundary is still known, it also withholds publication.
func (o *tapeObject) fail(err error, known bool) error {
	o.stop = err
	if !known {
		o.unusable = err
	}
	return err
}

// writeRecord writes one record and advances accepted by a fully accepted one.
func (o *tapeObject) writeRecord(ctx context.Context, record []byte) error {
	// Keep the host-known accepted byte counter bounded before admitting another command.
	recordBytes := len(record)
	if o.accepted > math.MaxUint64-uint64(recordBytes) {
		return o.fail(errors.New("tar accepted record counter overflow"), false)
	}

	// Only a known full record advances the contiguous physical acceptance boundary.
	result, err := o.device.Write(ctx, record)
	if !result.AcceptedKnown || result.Bytes != 0 && result.Bytes != recordBytes {
		return o.fail(errors.Join(err, errors.New("tar record acceptance is unknown or partial")), false)
	}
	if result.Bytes == recordBytes {
		o.accepted += uint64(recordBytes)
		o.capacity.returned(uint64(recordBytes))
	}

	// Only an exclusive, qualified capacity warning can retain these accepted records for completion.
	if result.EarlyWarning && errors.Is(err, tape.ErrEarlyWarning) {
		if !tape.WriteWarning(err, int64(recordBytes-result.Bytes), o.mode) || !o.Full(err) {
			return o.fail(err, false)
		}
		return o.fail(errors.Join(ErrTargetNoSpace, err), true)
	}
	if err != nil {
		// A cancellation settled before or after one whole command leaves the accepted boundary known.
		return o.fail(err, tape.OnlyCancellation(err))
	}
	if result.Bytes == 0 {
		return o.fail(io.ErrShortWrite, false)
	}
	return nil
}

// Finish keeps every Tape file: nothing on Tape is written over.
func (o *tapeObject) Finish(ctx context.Context, complete, _ bool) (accepted uint64, stop, err error) {
	// Settle issued capacity work before the closing commands.
	o.capacity.stop()

	// Device evidence the drive cannot confirm adds no boundary, and a Tape file without a member has none.
	if o.unusable != nil {
		return 0, o.stop, o.unusable
	}
	if !o.admitted {
		return 0, o.stop, nil
	}

	// The synchronized filemark and the position after it confirm the accepted records.
	err = o.writeFilemark(ctx, complete && o.stop == nil)
	if err == tape.ErrEarlyWarning {
		o.stop, err = errors.Join(o.stop, ErrTargetNoSpace, err), nil
	}
	if err == nil {
		err = o.checkCompletedPosition(ctx)
	}
	return o.accepted - o.start, o.stop, err
}

// writeFilemark writes the closing filemark of the Tape file and logs its outcome; terminated reports
// whether the end-of-archive blocks preceded it.
func (o *tapeObject) writeFilemark(ctx context.Context, terminated bool) error {
	logger := o.logger.WithContext(ctx)
	err := o.device.Filemarks(ctx, 1)
	switch err {
	case nil:
		logger.Infof("tar Tape file completed, end_of_archive=%t filemark=written", terminated)
	case tape.ErrEarlyWarning:
		logger.Warnf("tar Tape file completed, end_of_archive=%t filemark=written_at_early_warning", terminated)
	default:
		logger.WithError(err).Errorf("tar Tape file completion failed, end_of_archive=%t", terminated)
	}
	return err
}

// Begin checks the drive's reported start, when it reports one, against the first object of the prepared
// Tape file before any content or end-block emission; it records nothing.
func (o *tapeObject) Begin(ctx context.Context) error {
	if o.begun || o.navigator == nil {
		return o.beginErr
	}
	o.begun = true
	warning, err := o.checkStartPosition(ctx)
	switch {
	case err != nil:
		o.beginErr = o.fail(err, false)
	case warning:
		o.beginErr = o.fail(errors.Join(ErrTargetNoSpace, tape.ErrEarlyWarning), true)
	}
	return o.beginErr
}

// checkStartPosition reports whether the start lies beyond early warning, or an error when the position
// contradicts the prepared Tape file.
func (o *tapeObject) checkStartPosition(ctx context.Context) (warning bool, err error) {
	position, err := o.navigator.Position(ctx)
	if tape.CleanUnsupported(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read tar start position failed, %w", err)
	}
	if position.Beginning && o.start != 0 || position.FileKnown && position.File != o.file {
		return false, errors.New("tar start position contradicts the prepared Tape file")
	}
	if !position.ObjectKnown {
		return position.BeyondEarlyWarning, nil
	}
	if position.Partition != 0 {
		return false, errors.New("tar start position has an unsupported data partition")
	}
	object, _, known := entity.TarObject(o.file, o.start, uint32(o.mode.MaximumBytes))
	if !known || position.Object != object {
		return false, errors.New("tar start position contradicts the prepared Tape file offset")
	}
	o.positionChecked = true
	return position.BeyondEarlyWarning, nil
}

// checkCompletedPosition checks the synchronized filemark once after a checked start.
func (o *tapeObject) checkCompletedPosition(ctx context.Context) error {
	if !o.positionChecked {
		return nil
	}
	// The filemark follows the accepted records, so the next object is the next Tape file's first.
	object, _, known := entity.TarObject(o.file+1, o.accepted, uint32(o.mode.MaximumBytes))
	if !known || o.navigator.AddressBits() == 32 && object > math.MaxUint32 {
		return nil
	}
	position, err := o.navigator.Position(ctx)
	if tape.CleanUnsupported(err) || err == nil && !position.ObjectKnown {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read tar completed position failed, %w", err)
	}
	if position.Beginning || position.FileKnown && position.File != o.file+1 {
		return errors.New("tar completed position contradicts the completed Tape file")
	}
	if position.Partition != 0 || position.Object != object {
		return errors.New("tar completed position contradicts accepted records and filemark")
	}
	return nil
}

// tarCapacityStop reports whether only the known capacity/EW tree ended the writing, which permits
// completion of accepted members.
func tarCapacityStop(err error, mode tape.RecordMode) bool {
	return everyCause(err, func(cause error) (known, decided bool) {
		if failure, ok := cause.(*tape.CommandError); ok {
			return tape.WriteWarning(failure, int64(failure.Response.Residual), mode), true
		}
		return true, cause == tape.ErrEarlyWarning || capacityBoundary(cause)
	})
}

// capacityBoundary reports whether err itself is a boundary that admission or the engine names.
func capacityBoundary(err error) bool {
	return err == ErrTargetNoSpace || err == transfer.ErrTargetNoSpace || err == ErrCapacityBoundary
}

// everyCause reports whether classify knows every cause in the tree of err. An error that classify does
// not decide is taken apart; one without a cause is unknown.
func everyCause(err error, classify func(error) (known, decided bool)) bool {
	if known, decided := classify(err); decided {
		return known
	}

	// The engine and Archive preserve independent failures in either standard joins or multierror batches.
	var causes []error
	switch failure := err.(type) {
	case interface{ WrappedErrors() []error }:
		causes = failure.WrappedErrors()
	case interface{ Unwrap() []error }:
		causes = failure.Unwrap()
	case interface{ Unwrap() error }:
		return everyCause(failure.Unwrap(), classify)
	}
	for _, cause := range causes {
		if !everyCause(cause, classify) {
			return false
		}
	}
	return len(causes) != 0
}
