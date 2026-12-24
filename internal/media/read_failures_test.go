package media

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
)

// readItem stands in for one file handed to the engine; only its identity matters to the counter.
type readItem struct{ transfer.Item }

func issueReadItems(counter *ReadFailures, count int) []transfer.Item {
	items := make([]transfer.Item, count)
	for i := range items {
		items[i] = &readItem{}
	}
	counter.Issue(items)
	return items
}

func TestReadFailuresStopsAfterTheLimitInReadOrder(t *testing.T) {
	ioErr := fmt.Errorf("read source failed, %w", syscall.EIO)
	medium := fmt.Errorf("%w, %w", tape.ErrMediumError, &tape.CommandError{Sense: tape.Sense{Key: 3, ASC: 0x11}})
	type event struct {
		file uint64
		err  error
	}
	failures := func(first, count uint64, err error) []event {
		events := make([]event, 0, count)
		for file := first; file < first+count; file++ {
			events = append(events, event{file, err})
		}
		return events
	}
	for _, test := range []struct {
		name   string
		events []event
		// stopAt is the index of the event that must return the limit error, or -1.
		stopAt int
	}{
		{"ten I/O failures", failures(0, ReadFailureLimit, ioErr), ReadFailureLimit - 1},
		{"Tape medium errors count", failures(0, ReadFailureLimit, medium), ReadFailureLimit - 1},
		{"files given back unread do not count", failures(0, ReadFailureLimit, transfer.NotStarted(ioErr)), -1},
		{"nine failures stay below", failures(0, ReadFailureLimit-1, ioErr), -1},
		{"a read resets the run", append(append(failures(0, 9, ioErr), event{9, nil}), failures(10, 9, ioErr)...), -1},
		{"other failures neither count nor reset", append(append(failures(0, 5, ioErr),
			event{5, os.ErrNotExist}, event{6, os.ErrPermission}), failures(7, 5, ioErr)...), 11},
		{"read order, not arrival order", func() []event {
			// Failures of even files arrive before the successes of the odd files between them.
			var events []event
			for file := uint64(0); file < 2*ReadFailureLimit; file += 2 {
				events = append(events, event{file, ioErr})
			}
			for file := uint64(1); file < 2*ReadFailureLimit; file += 2 {
				events = append(events, event{file, nil})
			}
			return events
		}(), -1},
		{"an earlier file in flight holds the run back", append(failures(1, ReadFailureLimit, ioErr), event{0, nil}), ReadFailureLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			var counter ReadFailures
			items := issueReadItems(&counter, len(test.events))
			for index, event := range test.events {
				err := counter.Observe(items[event.file], event.err)
				if index == test.stopAt {
					if !errors.Is(err, ErrReadFailureLimit) {
						t.Fatalf("event %d: err = %v, want the limit", index, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("event %d: err = %v, want nil", index, err)
				}
			}
		})
	}
}

func TestReadFailuresNextCountsItemsInOrder(t *testing.T) {
	ioErr := fmt.Errorf("list directory failed, %w", syscall.EIO)
	run := func(counter *ReadFailures, count int, err error) error {
		var last error
		for range count {
			last = counter.Next(err)
		}
		return last
	}
	var counter ReadFailures
	if err := run(&counter, ReadFailureLimit-1, ioErr); err != nil {
		t.Fatalf("nine I/O failures: err = %v, want nil", err)
	}
	if err := counter.Next(os.ErrPermission); err != nil {
		t.Fatalf("other failure: err = %v, want nil", err)
	}
	if err := counter.Next(ioErr); !errors.Is(err, ErrReadFailureLimit) {
		t.Fatalf("tenth I/O failure, other failure between: err = %v, want the limit", err)
	}

	counter = ReadFailures{}
	if err := run(&counter, ReadFailureLimit-1, ioErr); err != nil {
		t.Fatalf("nine I/O failures: err = %v, want nil", err)
	}
	if err := counter.Next(nil); err != nil {
		t.Fatalf("a read: err = %v, want nil", err)
	}
	if err := run(&counter, ReadFailureLimit-1, ioErr); err != nil {
		t.Fatalf("a read resets the run: err = %v, want nil", err)
	}
}

func TestSplitCopyFailureSeparatesSourceAndTargetSides(t *testing.T) {
	source := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	target := &fs.PathError{Op: "write", Path: "out", Err: syscall.EIO}
	if read, write := SplitCopyFailure(transfer.Result{Err: os.ErrNotExist}); !errors.Is(read, os.ErrNotExist) || write != nil {
		t.Errorf("item failure = %v, %v", read, write)
	}
	if read, write := SplitCopyFailure(transfer.Result{Targets: []transfer.TargetResult{{Err: source}}}); !errors.Is(read, syscall.EIO) || write != nil {
		t.Errorf("source failure in a target = %v, %v", read, write)
	}
	read, write := SplitCopyFailure(transfer.Result{Targets: []transfer.TargetResult{{Err: target}}})
	if IsReadIOError(read) || !errors.Is(write, syscall.EIO) {
		t.Errorf("target failure = %v, %v; its read side must not count as an I/O failure", read, write)
	}
	if read, write := SplitCopyFailure(transfer.Result{Targets: []transfer.TargetResult{{}}}); read != nil || write != nil {
		t.Errorf("success = %v, %v", read, write)
	}
}
