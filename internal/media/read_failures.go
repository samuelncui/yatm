package media

import (
	"errors"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
)

// ReadFailureLimit is how many files in a row may fail with an I/O error before a read stops. A
// lost device or a damaged region fails file after file; scattered bad files have successful reads
// between them and never reach it.
const ReadFailureLimit = 10

// ErrReadFailureLimit stops a read whose files failed with I/O errors ReadFailureLimit times in a
// row. Callers treat it like a lost device: it describes the read, not the file it arrived with.
var ErrReadFailureLimit = usertext.With(fmt.Errorf("read stopped after %d files in a row failed with an I/O error", ReadFailureLimit), "The read stopped because %d files in sequence had read errors. Check the Media and the device. Then start again.", ReadFailureLimit)

// ReadFailures counts the files of one read that fail with an I/O error in a row. Issue and Observe
// count files in the order they are handed to the engine, not the order their results arrive: the
// engine delivers a failure at once but holds successes for its result batch, so arrival order would
// run failures together. Next counts the items of a caller that already handles them in order.
// A file that failed without an I/O error neither counts nor resets the run.
type ReadFailures struct {
	lock sync.Mutex
	// order holds the read position of every issued file whose result has not arrived yet.
	order  map[transfer.Item]uint64
	issued uint64
	next   uint64
	known  []readOutcome
	run    int
}

type readOutcome uint8

const (
	readOutcomeUnknown readOutcome = iota
	readOutcomeRead
	readOutcomeIOFailure
	readOutcomeOther
)

// Issue gives the files of one page the next positions in read order, before they are handed to
// the engine. Its one result per accepted item later observes each of them.
func (f *ReadFailures) Issue(items []transfer.Item) {
	f.lock.Lock()
	defer f.lock.Unlock()
	if f.order == nil {
		f.order = make(map[transfer.Item]uint64)
	}
	for _, item := range items {
		f.order[item] = f.issued
		f.issued++
	}
}

// outcomeOf classifies the result of reading one file: nil when its content was read, whatever it
// matched. A file that was given back unread carries the failure that stopped the run, not one of its own.
func outcomeOf(err error) readOutcome {
	if err == nil {
		return readOutcomeRead
	}
	if IsReadIOError(err) && !errors.Is(err, transfer.ErrNotStarted) {
		return readOutcomeIOFailure
	}
	return readOutcomeOther
}

// settle applies the next outcome in read order to the run and reports whether an I/O failure
// brought it to the limit. The caller holds the lock.
func (f *ReadFailures) settle(outcome readOutcome) bool {
	switch outcome {
	case readOutcomeRead:
		f.run = 0
	case readOutcomeIOFailure:
		f.run++
		return f.run >= ReadFailureLimit
	}
	return false
}

// Next records the outcome of the next item of a caller that handles its items one at a time, in
// order, such as a listing: nil when the item was read, whatever it matched. It returns
// ErrReadFailureLimit when this I/O failure brings the run to the limit. A caller uses Next or
// Issue and Observe, not both.
func (f *ReadFailures) Next(err error) error {
	outcome := outcomeOf(err)

	f.lock.Lock()
	defer f.lock.Unlock()
	if f.settle(outcome) {
		return ErrReadFailureLimit
	}
	return nil
}

// Observe records the read outcome of one issued file, the Job of its engine result: nil when its
// content was read, whatever it matched. It returns ErrReadFailureLimit while the run of I/O
// failures is at the limit. A file that was never issued is not counted.
func (f *ReadFailures) Observe(item transfer.Item, err error) error {
	outcome := outcomeOf(err)

	f.lock.Lock()
	defer f.lock.Unlock()
	file, ok := f.order[item]
	if !ok {
		return nil
	}
	delete(f.order, item)
	index := int(file - f.next)
	for len(f.known) <= index {
		f.known = append(f.known, readOutcomeUnknown)
	}
	f.known[index] = outcome

	// Advance over the settled prefix in read order; a file still in flight holds the rest back.
	settled, limit := 0, false
	for settled < len(f.known) && f.known[settled] != readOutcomeUnknown {
		limit = f.settle(f.known[settled]) || limit
		settled++
	}
	f.known, f.next = f.known[settled:], f.next+uint64(settled)
	if limit {
		return ErrReadFailureLimit
	}
	return nil
}

// errTargetOnly stands in for the read outcome of a file whose target failed for its own reason:
// whether the source was read in full is unknown, so it neither counts nor resets the read run.
var errTargetOnly = errors.New("target failed before the source outcome was known")

// SplitCopyFailure separates the read side of one transfer result from its target's own failure.
// The engine also reports a source failure inside the target error; transfer.ErrSourceRead tells the
// two apart.
// The read side is nil when the source was read in full.
func SplitCopyFailure(result transfer.Result) (readErr, targetErr error) {
	if result.Err != nil {
		return result.Err, nil
	}
	for _, target := range result.Targets {
		if target.Err == nil {
			continue
		}
		if errors.Is(target.Err, transfer.ErrSourceRead) {
			return target.Err, nil
		}
		return errTargetOnly, target.Err
	}
	return nil, nil
}
