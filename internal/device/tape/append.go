package tape

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/samuelncui/yatm/internal/usertext"
)

// errUnterminatedTail reports recorded data after the last filemark: the last write did not finish.
var errUnterminatedTail = usertext.With(errors.New("the Tape has no terminating filemark at its end: its last write did not finish, so APPEND cannot continue it; restore what it holds and FORMAT it again"), "The last write to this Tape did not finish. Restore the files from it. Then remove its Media and select FORMAT.")

// appendSpaceLimit is the largest count SPACE(6) carries.
const appendSpaceLimit = 0x7fffff

// VerifyAppendTail proves the terminal filemark, leaves the device at the post-mark write position
// and returns it; its object and file counters are the recorded EOD's logical object and filemark
// count. The Device must be prepared for reading with the Media's record policy.
// It tries the methods from the fastest the drive supports to the slowest: the long READ
// POSITION/LOCATE pair reports both counters at EOD; with the short pair READ POSITION reports the
// object and SPACE over filemarks from BOT counts the filemarks; without a pair SPACE over records
// from BOT counts both. A clean rejection of a command moves on to the next method. Any other
// failure, missing position evidence, an unterminated trailing record or a contradictory tail
// returns an error and never authorizes APPEND.
func (d *Device) VerifyAppendTail(ctx context.Context) (_ Position, err error) {
	defer func() { d.records.geometryError(err) }()
	if d.operation != Read {
		return Position{}, fmt.Errorf("APPEND tail verification requires read preparation")
	}
	navigation, err := d.Navigation(ctx)
	if err != nil {
		return Position{}, err
	}
	type method struct {
		navigation *Navigation
		end        func(context.Context, *Navigation) (Position, error)
	}
	var methods []method
	if navigation != nil && navigation.long {
		methods = append(methods, method{navigation, d.reportedAppendEnd})
	}
	if navigation != nil {
		short := navigation
		if navigation.long {
			short = &Navigation{records: navigation.records, bits: 32, opcode: 0x2b}
		}
		methods = append(methods, method{short, d.filemarkCountedAppendEnd})
	}
	methods = append(methods, method{nil, d.countedAppendEnd})
	for _, m := range methods {
		var end Position
		end, err = d.verifyAppendTail(ctx, m.navigation, m.end)
		if err == nil {
			return end, nil
		}
		if !CleanUnsupported(err) {
			break
		}
	}
	return Position{}, err
}

// verifyAppendTail finds the recorded EOD counters with one method and proves the tail with the same
// pair, or by SPACE without one.
func (d *Device) verifyAppendTail(ctx context.Context, navigation *Navigation, find func(context.Context, *Navigation) (Position, error)) (Position, error) {
	end, err := find(ctx, navigation)
	if err != nil {
		return Position{}, err
	}
	if end.Object == 0 || end.File == 0 || end.File == math.MaxUint64 || end.Object == math.MaxUint64 || end.File > end.Object {
		return Position{}, fmt.Errorf("APPEND EOD counters cannot establish a following archive: %w", ErrMalformed)
	}
	if err := d.proveAppendTail(ctx, navigation, end); err != nil {
		return Position{}, err
	}
	return end, nil
}

// reportedAppendEnd spaces to EOD and reads both counters from the long position form. SPACE to EOD
// does not by itself prove the preceding file is terminated.
func (d *Device) reportedAppendEnd(ctx context.Context, navigation *Navigation) (Position, error) {
	if err := d.records.Space(ctx, 3, 0); err != nil {
		return Position{}, fmt.Errorf("position APPEND at recorded EOD failed, %w", err)
	}
	end, err := navigation.Position(ctx)
	if err != nil {
		return Position{}, fmt.Errorf("observe APPEND EOD position failed, %w", err)
	}
	if end.Partition != 0 || end.ObjectKnown && navigation.bits == 32 && end.Object > math.MaxUint32 {
		return Position{}, fmt.Errorf("APPEND EOD position is outside the qualified navigation range: %w", ErrMalformed)
	}
	if !end.ObjectKnown || !end.FileKnown {
		return Position{}, fmt.Errorf("APPEND EOD position does not report object and file counters: %w", ErrMalformed)
	}
	return end, nil
}

// filemarkCountedAppendEnd counts the filemarks by SPACE over filemarks from BOT, which stops at EOD
// with the count it did not space over, and then reads the EOD object from the short position form.
func (d *Device) filemarkCountedAppendEnd(ctx context.Context, navigation *Navigation) (Position, error) {
	if err := d.records.Rewind(ctx); err != nil {
		return Position{}, fmt.Errorf("rewind to count APPEND filemarks failed, %w", err)
	}
	files := uint64(0)
	for {
		err := d.records.Space(ctx, 1, appendSpaceLimit)
		if err == nil {
			files += appendSpaceLimit
			continue
		}
		stop, ok := err.(*SpaceBoundary)
		if !ok || !stop.EOD {
			return Position{}, fmt.Errorf("count APPEND filemarks to recorded EOD failed, %w", err)
		}
		files += uint64(appendSpaceLimit - stop.Residual)
		break
	}
	end, err := navigation.Position(ctx)
	if err != nil {
		return Position{}, fmt.Errorf("observe APPEND EOD position failed, %w", err)
	}
	if end.Partition != 0 || !end.ObjectKnown {
		return Position{}, fmt.Errorf("APPEND EOD position does not report the object in partition zero: %w", ErrMalformed)
	}
	end.File, end.FileKnown = files, true
	return end, nil
}

// countedAppendEnd counts records and filemarks by SPACE over records from BOT: each stop at a
// filemark or at EOD reports the records it did not space over. Records after the last filemark are
// an unterminated tail.
func (d *Device) countedAppendEnd(ctx context.Context, _ *Navigation) (Position, error) {
	if err := d.records.Rewind(ctx); err != nil {
		return Position{}, fmt.Errorf("rewind to count APPEND records failed, %w", err)
	}
	var records, files, trailing uint64
	for {
		err := d.records.Space(ctx, 0, appendSpaceLimit)
		spaced := uint64(appendSpaceLimit)
		stop, ok := err.(*SpaceBoundary)
		switch {
		case err == nil:
		case ok:
			spaced -= uint64(stop.Residual)
		default:
			return Position{}, fmt.Errorf("count APPEND records to recorded EOD failed, %w", err)
		}
		records, trailing = records+spaced, trailing+spaced
		if err == nil {
			continue
		}
		if stop.EOD {
			break
		}
		files, trailing = files+1, 0
	}
	if trailing != 0 {
		return Position{}, errUnterminatedTail
	}
	return Position{Object: records + files, File: files, ObjectKnown: true, FileKnown: true}, nil
}

// proveAppendTail requires a zero-byte filemark as the last recorded object, immediately followed by
// zero-byte EOD, and leaves the device after that filemark. A pair locates the filemark and checks
// each reported position, restoring the post-mark position afterwards; without one SPACE moves back
// over the final filemark, and the READ that meets EOD ends immediately after the last recorded
// object (SSC-3 §6.4), the write position.
func (d *Device) proveAppendTail(ctx context.Context, navigation *Navigation, end Position) error {
	if navigation != nil {
		if err := navigation.Locate(ctx, 0, end.Object-1); err != nil {
			return fmt.Errorf("locate APPEND terminating filemark failed, %w", err)
		}
		before, err := navigation.Position(ctx)
		if err != nil {
			return fmt.Errorf("verify APPEND terminating filemark position failed, %w", err)
		}
		if !appendPositionMatches(before, end.Object-1, end.File-1, navigation.long) {
			return errUnterminatedTail
		}
	} else if err := d.records.Space(ctx, 1, -1); err != nil {
		return fmt.Errorf("space back over APPEND terminating filemark failed, %w", err)
	}

	buffer := make([]byte, d.records.Mode.MaximumBytes)
	mark, err := d.records.Read(ctx, buffer)
	if err != nil {
		return fmt.Errorf("read APPEND terminating filemark failed, %w", err)
	}
	if !mark.AcceptedKnown || mark.Bytes != 0 || !mark.Filemark || mark.EOD || mark.Sense.EOM || mark.Sense.ILI {
		return fmt.Errorf("APPEND requires a proven terminating filemark without trailing data: %w", ErrMalformed)
	}
	tail, err := d.records.Read(ctx, buffer)
	if err != nil {
		return fmt.Errorf("read APPEND recorded EOD failed, %w", err)
	}
	if !tail.AcceptedKnown || tail.Bytes != 0 || !tail.EOD || tail.Filemark || tail.Sense.Filemark || tail.Sense.ILI {
		return fmt.Errorf("APPEND requires recorded EOD immediately after the terminating filemark: %w", ErrMalformed)
	}
	if navigation == nil {
		return nil
	}

	// Reading EOD may move the host cursor; restore and reobserve the original post-mark point.
	if err := navigation.Locate(ctx, 0, end.Object); err != nil {
		return fmt.Errorf("restore proven APPEND position failed, %w", err)
	}
	restored, err := navigation.Position(ctx)
	if err != nil {
		return fmt.Errorf("verify restored APPEND position failed, %w", err)
	}
	if !appendPositionMatches(restored, end.Object, end.File, navigation.long) {
		return fmt.Errorf("restored APPEND position contradicts proven EOD: %w", ErrMalformed)
	}
	return nil
}

// appendPositionMatches compares a reported position with the expected object and, from the long
// form, the expected filemark count.
func appendPositionMatches(position Position, object, file uint64, long bool) bool {
	return position.Partition == 0 && position.ObjectKnown && position.Object == object &&
		(!long || position.FileKnown && position.File == file)
}
