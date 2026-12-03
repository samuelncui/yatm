package tapetest

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/internal/device/tape"
)

// ScriptedTransport scripts a Tape transport. Respond answers each command and may delegate to the
// wrapped Transport, which also answers when Respond is nil. Close reaches the wrapped Transport
// when one exists and otherwise returns CloseErr.
type ScriptedTransport struct {
	tape.Transport
	Respond  func(context.Context, tape.Command) (tape.Response, error)
	Closed   int
	CloseErr error
}

func (f *ScriptedTransport) Execute(ctx context.Context, command tape.Command) (tape.Response, error) {
	if f.Respond == nil {
		return f.Transport.Execute(ctx, command)
	}
	return f.Respond(ctx, command)
}

func (f *ScriptedTransport) Close() error {
	f.Closed++
	if f.Transport != nil {
		return f.Transport.Close()
	}
	return f.CloseErr
}

// NativeTransport exposes the same complete optional method set as Linux SG over any Transport.
type NativeTransport struct {
	tape.Transport
}

func (f *NativeTransport) EnsureTransfer(ctx context.Context, _ int) error {
	return ctx.Err()
}

func (f *NativeTransport) ExecuteCapacity(ctx context.Context, command tape.Command) (tape.Response, error) {
	if err := ctx.Err(); err != nil {
		return tape.Response{}, err
	}
	return f.Execute(ctx, command)
}

// BoundedTransport reserves transfers up to a fixed adapter limit, like Linux SG readback.
type BoundedTransport struct {
	tape.Transport
	Limit int
}

func (f *BoundedTransport) EnsureTransfer(_ context.Context, size int) error {
	if size > f.Limit {
		return fmt.Errorf("SG reserved buffer %d is smaller than selected record %d", f.Limit, size)
	}
	return nil
}
