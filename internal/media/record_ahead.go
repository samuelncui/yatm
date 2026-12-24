package media

import (
	"context"
	"errors"
	"sync"

	"github.com/samuelncui/yatm/internal/device/tape"
)

// recordAhead is the one buffer behind a Tape. It reads records ahead of its Session, counted in bytes, so
// that the Tape keeps streaming while what the Session feeds falters, whatever the sizes of the files are,
// and lends each record to the Session where it lies. To the Session it is the drive itself, standing where
// the Session has read to.
//
// It reads at most as much ahead as the Session has read in a row, so a read of a few scattered files
// costs little that nobody wants, while a long one soon has the whole buffer. A buffer that filled up
// drains by half before the Tape starts again. The slot that became free last is filled first, so a
// Session that keeps up with the drive stays in a few slots, which the processor has in its cache, and
// takes memory for the others only once it falls behind. One goroutine at a time uses it.
type recordAhead struct {
	tarRecordDevice
	tarNavigator
	buffer []byte
	record int

	mu      sync.Mutex
	changed *sync.Cond // signals every change below
	// The buffer has a slot for each record. order holds the slots of the held whole records from start on,
	// wrapping around, of which the first one is lent to the Session once it has any. free are the others,
	// except the one that is read into.
	order, free []int
	start, held int
	lent        bool
	inRow       int  // records the Session has asked for since the last motion
	full        bool // the buffer filled up and has not drained by half yet
	// ended is set once the drive returned anything but a whole record, which the Session gets after the
	// held ones: outcome and failure, with the bytes in tail.
	ended   bool
	outcome tape.RecordResult
	failure error
	tail    []byte
	running bool // the goroutine reads or is about to
	stopped bool // the goroutine must end
	ctx     context.Context
}

// newRecordAhead wraps device, whose records all have record bytes, with a buffer of at least one record.
// navigator may be nil.
func newRecordAhead(device tarRecordDevice, navigator tarNavigator, record int, bytes int64) *recordAhead {
	a := &recordAhead{tarRecordDevice: device, tarNavigator: navigator, record: record, buffer: make([]byte, max(bytes/int64(record), 1)*int64(record))}
	a.changed = sync.NewCond(&a.mu)
	a.order = make([]int, len(a.buffer)/record)
	for slot := len(a.order) - 1; slot >= 0; slot-- {
		a.free = append(a.free, slot)
	}
	return a
}

// release makes the slot of the first held record free.
func (a *recordAhead) release() {
	a.free = append(a.free, a.order[a.start])
	a.start, a.held, a.lent = (a.start+1)%len(a.order), a.held-1, false
}

func (a *recordAhead) slot(index int) []byte { return a.buffer[index*a.record : (index+1)*a.record] }

// unread returns how many records the drive has read that the Session has not.
func (a *recordAhead) unread() int {
	if a.lent {
		return a.held - 1
	}
	return a.held
}

// next returns the next record, which the Session may read until it asks for another one or the drive
// moves.
func (a *recordAhead) next(ctx context.Context) ([]byte, tape.RecordResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// The record lent so far makes room, and one more in a row may be read ahead.
	a.ctx = ctx
	if a.lent {
		a.release()
		a.full = a.full && a.held > len(a.order)/2
	}
	a.inRow++
	a.changed.Broadcast()

	// A canceled Session does not wait for the drive.
	if a.running && a.held == 0 && !a.ended {
		defer context.AfterFunc(ctx, func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.changed.Broadcast()
		})()
	}
	for a.running && a.held == 0 && !a.ended && ctx.Err() == nil {
		a.changed.Wait()
	}
	switch {
	case ctx.Err() != nil:
		return nil, tape.RecordResult{AcceptedKnown: true}, ctx.Err()
	case a.held > 0:
	case a.ended:
		a.ended = false
		return a.tail, a.outcome, a.failure
	default:
		// The first record after a motion comes from the drive at once, and the next ones are read ahead.
		if data, result, err := a.read(); !whole(result, err, a.record) {
			return data, result, err
		}
		a.running, a.stopped = true, false
		go a.run()
	}
	a.lent = true
	return a.slot(a.order[a.start]), tape.RecordResult{Bytes: a.record, AcceptedKnown: true}, nil
}

// whole reports a read that returned one record and nothing else.
func whole(result tape.RecordResult, err error, record int) bool {
	return err == nil && result.AcceptedKnown && !result.Filemark && !result.EOD && result.Bytes == record
}

// run reads ahead until the drive returns anything but a whole record, or stop.
func (a *recordAhead) run() {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		a.running = false
		a.changed.Broadcast()
	}()
	for {
		for !a.stopped && (a.full || len(a.free) == 0 || a.unread() >= a.inRow) {
			a.changed.Wait()
		}
		if a.stopped {
			return
		}

		if tail, result, err := a.read(); !whole(result, err, a.record) {
			a.ended, a.tail, a.outcome, a.failure = true, tail, result, err
			return
		}
		a.full = len(a.free) == 0
		a.changed.Broadcast()
	}
}

// read reads the next record into a free slot, which nothing else touches meanwhile, and holds a whole
// one. The caller holds mu.
func (a *recordAhead) read() ([]byte, tape.RecordResult, error) {
	last := len(a.free) - 1
	index, ctx := a.free[last], a.ctx
	a.free = a.free[:last]
	a.mu.Unlock()
	result, err := a.tarRecordDevice.Read(ctx, a.slot(index))
	a.mu.Lock()
	if !whole(result, err, a.record) {
		a.free = append(a.free, index)
		return a.slot(index)[:min(max(result.Bytes, 0), a.record)], result, err
	}
	a.order[(a.start+a.held)%len(a.order)] = index
	a.held++
	return nil, result, nil
}

// stop ends reading ahead and forgets what was read, before the drive moves or is released. It returns
// how many records the drive stands behind the Session, and what it met there.
func (a *recordAhead) stop() (records int, ended bool, outcome tape.RecordResult, failure error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopped = true
	a.changed.Broadcast()
	for a.running {
		a.changed.Wait()
	}
	records, ended = a.unread(), a.ended
	for a.held > 0 {
		a.release()
	}
	a.inRow, a.full, a.ended = 0, false, false
	return records, ended, a.outcome, a.failure
}

func (a *recordAhead) Rewind(ctx context.Context) error {
	a.stop()
	return a.tarRecordDevice.Rewind(ctx)
}

func (a *recordAhead) Locate(ctx context.Context, partition uint32, object uint64) error {
	a.stop()
	return a.tarNavigator.Locate(ctx, partition, object)
}

func (a *recordAhead) Position(ctx context.Context) (tape.Position, error) {
	if err := a.settled(ctx); err != nil {
		return tape.Position{}, err
	}
	return a.tarNavigator.Position(ctx)
}

// Space moves from where the Session has read to.
func (a *recordAhead) Space(ctx context.Context, code byte, count int32) error {
	if err := a.settled(ctx); err != nil {
		return err
	}
	return a.tarRecordDevice.Space(ctx, code, count)
}

func (a *recordAhead) settled(ctx context.Context) error {
	known, err := a.settle(ctx)
	if err == nil && !known {
		err = errors.New("the position of the Tape is unknown after a failed read")
	}
	return err
}

// settle returns the drive to where the Session has read to, before a motion that counts from there. It
// reports false when a read ahead of the Session failed or met a record that is not a whole one, which
// leaves the position of the drive unknown.
func (a *recordAhead) settle(ctx context.Context) (known bool, err error) {
	records, ended, outcome, failure := a.stop()
	if ended && (failure != nil || !outcome.Filemark && !outcome.EOD) {
		return false, nil
	}
	if ended && outcome.Filemark {
		if err := a.tarRecordDevice.Space(ctx, spaceFilemarks, -1); err != nil {
			return false, err
		}
	}
	for records > 0 {
		count := min(records, tarSpaceLimit)
		if err := a.tarRecordDevice.Space(ctx, spaceRecords, -int32(count)); err != nil {
			return false, err
		}
		records -= count
	}
	return true, nil
}
