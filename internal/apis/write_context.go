package apis

import (
	"context"
	"sync/atomic"

	"github.com/samuelncui/yatm/internal/tools"
	"google.golang.org/grpc"
)

// detachWrite gives an accepted write a context that keeps the request's values but not its
// cancellation, so a disconnecting caller never interrupts it halfway. Only server shutdown cancels
// it, and a multi-step write stops at its next check between atomic steps.
func detachWrite(ctx context.Context) (context.Context, context.CancelFunc) {
	detached, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(tools.ShutdownContext, cancel)
	return detached, func() {
		stop()
		cancel()
	}
}

// writeStream carries a streaming write's detached context. Once a send fails, which gRPC answers
// by ending the stream for its caller, later sends report success without sending, so the write goes
// on instead of failing on its next result.
type writeStream struct {
	grpc.ServerStream
	ctx  context.Context
	gone atomic.Bool
}

func (s *writeStream) Context() context.Context {
	return s.ctx
}

func (s *writeStream) SendMsg(m any) error {
	if s.gone.Load() {
		return nil
	}
	if err := s.ServerStream.SendMsg(m); err != nil {
		s.gone.Store(true)
	}
	return nil
}
