package tape

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"syscall"
	"time"
)

// capacityTransport owns one lazy query attachment and a brief attempt-wide terminal gate.
// Primary and query lanes each bound one pregranted lifetime; the mutex never spans native I/O.
// The media session owns stopping its observer before completion/controls; Close joins raw lifetimes.
type capacityTransport struct {
	mu        sync.Mutex
	closed    bool
	failure   error
	lane      chan struct{}
	open      func() (*serializedTransport, error)
	query     *serializedTransport
	withdrawn bool
	closeOnce sync.Once
	closeErr  error
}

func newCapacityTransport(primary *serializedTransport, open func() (*serializedTransport, error)) *capacityTransport {
	lane := make(chan struct{}, 1)
	lane <- struct{}{}
	t := &capacityTransport{lane: lane, open: open}
	primary.grant = t.grant
	primary.finish = t.finishPrimary
	return t
}

func exactCapacityCommand(command Command) bool {
	return command.Direction == FromDevice && len(command.Data) == MaxQueryBytes &&
		command.Timeout >= time.Millisecond && command.Timeout <= capacityObservationTimeout &&
		bytes.Equal(command.CDB, []byte{0x4d, 0, 0x4c, 0, 0, 0, 0, 0x10, 0, 0})
}

func (t *capacityTransport) grant() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failure != nil {
		return t.failure
	}
	if t.closed {
		return io.ErrClosedPipe
	}
	return nil
}

func (t *capacityTransport) fail(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failure == nil {
		t.failure = err
	} else {
		// Each lane has at most one pregranted lifetime; retain a later uncertainty/cleanup cause too.
		t.failure = errors.Join(t.failure, err)
	}
	return t.failure
}

func (t *capacityTransport) finishPrimary(command Command, response Response, err error) error {
	// Preparation uses the primary lane, but an optional settled query failure cannot poison WRITE.
	if exactCapacityCommand(command) && (onlyCapacityQueryError(err) || CleanUnsupported(err)) {
		return err
	}

	if err != nil {
		t.fail(err)
	}
	return err
}

func (t *capacityTransport) finishQuery(command Command, response Response, err error) error {
	// Settled query-local failures retain the attachment and writer for subsequent attempts.
	if err == nil {
		err = checkCommandResponse(command, response)
	}
	if onlyCapacityQueryError(err) {
		return err
	}

	// Native uncertainty closes shared admission; malformed counter data is only an unavailable observation.
	if CleanUnsupported(err) {
		t.withdrawn = true
	} else if err != nil {
		t.fail(err)
	}
	return err
}

func (t *capacityTransport) execute(ctx context.Context, command Command) (Response, error) {
	// Attachment belongs to the same lifetime as the query; Close cannot overtake it.
	if !exactCapacityCommand(command) {
		return Response{}, fmt.Errorf("command is outside the private capacity allowlist")
	}
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-t.lane:
	}
	defer func() { t.lane <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if err := t.grant(); err != nil {
		return Response{}, err
	}
	if t.withdrawn {
		return Response{}, ErrUnsupported
	}
	if t.query == nil {
		query, err := t.open()
		if err != nil {
			t.withdrawn = true
			if cleanCapacityAttachmentAbsence(err) {
				return Response{}, fmt.Errorf("capacity attachment unavailable: %w", ErrUnsupported)
			}
			return Response{}, t.fail(err)
		}
		if query == nil {
			return Response{}, t.fail(fmt.Errorf("capacity attachment is absent: %w", ErrMalformed))
		}
		query.grant, query.finish = t.grant, t.finishQuery
		t.query = query
	}
	return t.query.Execute(ctx, command)
}

func cleanCapacityAttachmentAbsence(err error) bool {
	// A joined cleanup cause is never optional, even if another cause was a permission rejection.
	if _, joined := err.(interface{ Unwrap() []error }); joined {
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return cleanCapacityAttachmentAbsence(wrapped.Unwrap())
	}
	return err == ErrUnsupported || err == syscall.EACCES || err == syscall.EPERM ||
		err == syscall.EMFILE || err == syscall.ENFILE || err == syscall.ENOMEM
}

func (t *capacityTransport) Close() error {
	// Permanently close grants first, then join lazy attachment/native execution before closing its fd.
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		<-t.lane
		defer func() { t.lane <- struct{}{} }()
		if t.query != nil {
			if err := t.query.Close(); err != nil {
				t.closeErr = &UncertainError{Cause: err}
			}
		}
		t.mu.Lock()
		if errors.Is(t.failure, ErrUncertain) {
			t.closeErr = errors.Join(t.closeErr, t.failure)
		}
		t.mu.Unlock()
	})
	return t.closeErr
}
