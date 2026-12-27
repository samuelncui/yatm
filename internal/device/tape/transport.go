// Package tape owns raw sequential-device transport and passive observations. Callers must hold
// the Executor's device lease before opening a transport; configured LTFS adapters remain separate.
package tape

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
)

// Direction uses SG's one-way transfer forms. No command transfers in both directions.
type Direction int32

const (
	NoData           Direction = -1
	ToDevice         Direction = -2
	FromDevice       Direction = -3
	MaxTransferBytes           = 0xffffff
	MaxQueryBytes              = 4096
)

// Command owns its buffers until Execute returns, including after context cancellation.
type Command struct {
	CDB       []byte
	Direction Direction
	Data      []byte
	Timeout   time.Duration
	validate  func(Response) error
}

// Response preserves native status and residual evidence; residuals alone do not prove write acceptance.
type Response struct {
	Completed                bool
	Status                   byte
	MessageStatus            byte
	HostStatus, DriverStatus uint16
	Residual                 int32
	Sense                    []byte
}

// Transport serializes primary commands. An in-flight command settles before cancellation returns;
// unknown physical outcomes remain errors and cannot authorize a later command or publication.
type Transport interface {
	Execute(context.Context, Command) (Response, error)
	Close() error
}

var (
	ErrUnsupported = errors.New("raw Tape transport is unsupported")
	ErrUncertain   = usertext.With(errors.New("Tape command outcome is unknown"), "The drive did not confirm its last command. Check the drive and its cable. Then restart the service.")
	ErrMalformed   = errors.New("malformed Tape command response")
)

// UncertainError retains the underlying transport failure and signals retained device unavailability.
type UncertainError struct{ Cause error }

func (e *UncertainError) Error() string   { return fmt.Sprintf("%s: %v", ErrUncertain, e.Cause) }
func (e *UncertainError) Unwrap() []error { return []error{ErrUncertain, e.Cause} }

// serializedTransport owns admission, synchronous command lifetime and terminal cleanup.
// The syscall remains synchronous: no cancellation goroutine can release an active descriptor.
type serializedTransport struct {
	lane      chan struct{}
	execute   func(Command) (Response, error)
	close     func() error
	closed    bool
	uncertain error
	// writer marks a read/write descriptor, which every Job lease opens: a settled loss of the medium
	// fails the command for it. Passive inspection opens read-only.
	writer    bool
	closeOnce sync.Once
	closeErr  error
	grant     func() error
	finish    func(Command, Response, error) error
}

func newSerializedTransport(execute func(Command) (Response, error), close func() error) *serializedTransport {
	lane := make(chan struct{}, 1)
	lane <- struct{}{}
	return &serializedTransport{lane: lane, execute: execute, close: close}
}

func (t *serializedTransport) Execute(ctx context.Context, command Command) (Response, error) {
	// Reject invalid bounds before taking the command lane or exposing buffers to the kernel.
	if len(command.CDB) < 6 || len(command.CDB) > 16 || len(command.Data) > MaxTransferBytes {
		return Response{}, fmt.Errorf("invalid Tape command or transfer size")
	}
	if command.Timeout < time.Millisecond || command.Timeout > 24*time.Hour {
		return Response{}, fmt.Errorf("invalid Tape command timeout")
	}
	if command.Direction != NoData && command.Direction != ToDevice && command.Direction != FromDevice {
		return Response{}, fmt.Errorf("invalid Tape transfer direction")
	}
	if command.Direction == NoData && len(command.Data) != 0 {
		return Response{}, fmt.Errorf("no-data Tape command has a transfer buffer")
	}

	// Cancellation applies to admission; once admitted, this owner waits for the ioctl to settle.
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-t.lane:
	}
	defer func() { t.lane <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if t.closed {
		return Response{}, io.ErrClosedPipe
	}
	if t.uncertain != nil {
		return Response{}, t.uncertain
	}
	if t.grant != nil {
		if err := t.grant(); err != nil {
			return Response{}, err
		}
	}

	response, err := t.execute(command)
	if !response.Completed && err == nil {
		err = &UncertainError{Cause: fmt.Errorf("Tape completion status is absent")}
	}

	// Validate physical outcome before releasing the lane to a subsequent command.
	if response.Completed {
		validationErr := checkCommandResponse(command, response)
		if response.Residual < 0 || int64(response.Residual) > int64(len(command.Data)) {
			validationErr = &UncertainError{Cause: ErrMalformed}
		}
		if command.validate != nil {
			validationErr = errors.Join(validationErr, command.validate(response))
		}
		if errors.Is(validationErr, ErrUncertain) || onlyCapacityQueryError(validationErr) {
			err = errors.Join(err, validationErr)
		}
	}
	if t.writer && err == nil && response.Completed {
		err = mediumLoss(command, response)
	}
	if t.finish != nil {
		err = t.finish(command, response, err)
	}
	if errors.Is(err, ErrUncertain) {
		t.uncertain = err
	}
	return response, errors.Join(err, ctx.Err())
}

// mediumLoss returns the failure of a settled NO MEDIUM or NOT READY response, which no later command
// can undo. A control flow that expects a settled readiness response validates it instead.
func mediumLoss(command Command, response Response) error {
	failure := CheckResponse(response)
	reason := Reason(failure)
	if reason != entity.DeviceReason_DEVICE_REASON_NO_MEDIUM && reason != entity.DeviceReason_DEVICE_REASON_NOT_READY {
		return nil
	}
	if command.validate != nil {
		return command.validate(response)
	}
	return failure
}

func (t *serializedTransport) Close() error {
	// Closing waits behind every active command and never sends a reset, unload or filemark.
	t.closeOnce.Do(func() {
		<-t.lane
		defer func() { t.lane <- struct{}{} }()
		t.closed = true
		t.closeErr = errors.Join(t.close(), t.uncertain)
	})
	return t.closeErr
}
