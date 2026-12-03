package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

func TestReservationsSettleOnceAndWake(t *testing.T) {
	var reservations Reservations
	require.False(t, reservations.Open())
	require.NoError(t, reservations.Wait(context.Background(), nil))

	var settled []int64
	closed := reservations.Encoding(compression.StreamOptions{}, func(n int64) { settled = append(settled, n) })
	abandoned := reservations.Encoding(compression.StreamOptions{}, func(n int64) { settled = append(settled, n) })
	require.True(t, reservations.Open())

	// Wait blocks while a reservation is open and ends with the context.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, reservations.Wait(ctx, nil), context.DeadlineExceeded)

	// A cancel with a cause is still the plain context error, and a hard stop ends the wait with its own.
	causeCtx, cancelCause := context.WithCancelCause(context.Background())
	cancelCause(errors.New("operator cause"))
	require.Equal(t, context.Canceled, reservations.Wait(causeCtx, nil))
	stopped := make(chan struct{})
	close(stopped)
	require.Error(t, reservations.Wait(context.Background(), stopped))

	done := make(chan error, 1)
	go func() { done <- reservations.Wait(context.Background(), nil) }()
	closed.Settle(7)
	abandoned.Abandon()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the last reservation settled")
	}
	require.False(t, reservations.Open())

	// A second settlement, as an abandon after the encoder closed, changes nothing.
	closed.Abandon()
	closed.Settle(9)
	require.Equal(t, []int64{7, 0}, settled)

	// The next reservation opens a new wait.
	next := reservations.Encoding(compression.StreamOptions{}, func(int64) {})
	require.True(t, reservations.Open())
	next.Abandon()
	require.False(t, reservations.Open())
}
