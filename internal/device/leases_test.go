package device

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLeasesHoldOnceAndReleaseTogether(t *testing.T) {
	queue := NewQueue()
	leases := queue.NewLeases()
	require.NoError(t, leases.Acquire(context.Background(), "tape:a", nil))
	require.NoError(t, leases.Acquire(context.Background(), "tape:a", func() { t.Error("an attempt must not queue behind its own lease") }))
	require.NoError(t, leases.Acquire(context.Background(), "volume:b", nil))
	require.True(t, leases.Holds("tape:a"))
	require.True(t, queue.Held("tape:a"))

	leases.Release()
	leases.Release()
	require.False(t, queue.Held("tape:a"))
	require.False(t, queue.Held("volume:b"))
	require.ErrorContains(t, leases.Acquire(context.Background(), "tape:a", nil), "ended while acquiring")
	require.False(t, queue.Held("tape:a"))
}

func TestLeasesRetainedKeyStaysUnavailableAfterRelease(t *testing.T) {
	queue := NewQueue()
	leases := queue.NewLeases()
	require.NoError(t, leases.Acquire(context.Background(), "tape:a", nil))
	require.NoError(t, leases.Acquire(context.Background(), "volume:b", nil))
	leases.Retain("tape:a", "cleanup failed")
	leases.Retain("tape:other", "not held, ignored")

	leases.Release()
	require.True(t, queue.Held("tape:a"))
	require.Equal(t, "cleanup failed", queue.Unavailable("tape:a"))
	require.False(t, queue.Held("volume:b"))
	require.Empty(t, queue.Unavailable("tape:other"))
}

func TestLeasesWaitCallbackRunsOutsideTheQueueLock(t *testing.T) {
	queue := NewQueue()
	release, acquired := queue.TryAcquire("tape:a")
	require.True(t, acquired)
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leases := queue.NewLeases()
	waiting := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- leases.Acquire(ctx, "tape:a", func() {
			if queue.lock.TryLock() {
				queue.lock.Unlock()
			} else {
				t.Error("queued callback still holds the queue lock")
			}
			if leases.lock.TryLock() {
				leases.lock.Unlock()
			} else {
				t.Error("queued callback still holds the leases lock")
			}
			close(waiting)
		})
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("queued callback did not run")
	}

	// Cancellation removes the queued admission while the original holder keeps ownership.
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	require.False(t, leases.Holds("tape:a"))
	require.True(t, queue.Held("tape:a"))
}
