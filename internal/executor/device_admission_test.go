package executor

import (
	"context"
	"sync"
	"testing"
	"time"

	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/stretchr/testify/require"
)

func TestMediaQueueCallbacksRunOutsideAdmissionLocks(t *testing.T) {
	for _, kind := range []string{"Tape", "Volume"} {
		t.Run(kind, func(t *testing.T) {
			// Both backend kinds must release admission locks before publishing a queued phase.
			exe := New(nil, nil, nil, []string{"/dev/nst0"}, Paths{}, Scripts{}, nil)
			// The original holder owns the resource that the cancelled waiter must never keep.
			var release func()
			var held func() bool
			acquire := func(ctx context.Context, onWait func()) error {
				return exe.AcquireTapeDevice(ctx, 1, "/dev/nst0", onWait)
			}
			if kind == "Tape" {
				var acquired bool
				var err error
				release, acquired, err = exe.tapes.TryAcquire("/dev/nst0")
				require.NoError(t, err)
				require.True(t, acquired)
				held = func() bool { return exe.tapes.List(context.Background())[0].Busy }
			} else {
				var acquired bool
				release, acquired = exe.queue.TryAcquire(devicepkg.VolumeKey("volume0"))
				require.True(t, acquired)
				acquire = func(ctx context.Context, onWait func()) error {
					return acquireTestVolume(exe, ctx, 1, "volume0", onWait)
				}
				held = func() bool { return exe.queue.Held(devicepkg.VolumeKey("volume0")) }
			}
			require.NoError(t, exe.beginAttempt(1, func(error) {}))
			t.Cleanup(func() { exe.endAttempt(1) })
			release = sync.OnceFunc(release)
			defer release()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			waiting := make(chan struct{})
			result := make(chan error, 1)
			go func() {
				result <- acquire(ctx, func() {
					for _, lock := range []struct {
						name string
						lock *sync.Mutex
					}{
						{name: "attempt", lock: &exe.attemptsLock},
					} {
						if lock.lock.TryLock() {
							lock.lock.Unlock()
						} else {
							t.Errorf("queued callback still holds %s lock", lock.name)
						}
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
			require.True(t, held(), "the original holder keeps the resource")
			release()
			require.False(t, held(), "the cancelled waiter holds no lease")
		})
	}
}
