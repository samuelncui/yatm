package media

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestTarCapacityLocalMissesKeepWriteAndRecover(t *testing.T) {
	for _, failure := range []error{context.DeadlineExceeded, syscall.EBUSY, fmt.Errorf("capacity sample: %w", context.DeadlineExceeded),
		tape.ErrMalformed, errors.Join(context.DeadlineExceeded, tape.ErrMalformed)} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Five failed samples cannot replace cached space or withdraw the next observation.
				entered, release := make(chan struct{}), make(chan struct{})
				releaseQuery := sync.OnceFunc(func() { close(release) })
				options := tarTestOptions(t, false, 4096)
				options.Capacity = tarCapacityTestOptions(100000)
				options.Capacity.Interval = 5 * time.Second
				calls := 0
				options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
					calls++
					switch {
					case calls <= 5:
						return tarCapacityTestSample(0, tape.CapacityEstimate), failure
					case calls == 6:
						close(entered)
						select {
						case <-release:
							return tarCapacityTestSample(20000, tape.CapacityEstimate), nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					default:
						return nil, tape.ErrUnsupported
					}
				}
				session, err := newTarTestWriteSession(&tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}}, options)
				require.NoError(t, err)
				budget := session.tape().capacity
				t.Cleanup(func() { releaseQuery(); budget.stop() })
				stopped := make(chan struct{})
				go func() { budget.worker.Wait(); close(stopped) }()
				select {
				case <-entered:
				case <-stopped:
					t.Fatal("local sample failures withdrew the observer before recovery")
				}
				require.Equal(t, 6, calls)
				require.Equal(t, 100000-budget.closure, budget.available())

				// A held query cannot block WRITE or erase its concurrent capacity debit.
				writeTarPositionMember(t, session, "member", 3584)
				session.settle()
				require.Equal(t, 100000-budget.closure-uint64(tarRawSize(3584)), budget.available())
				require.Equal(t, uint64(4096), budget.returnedBytes)
				releaseQuery()
				<-stopped
				require.Equal(t, 7, calls)
				require.Equal(t, 20000-budget.closure-uint64(tarRawSize(3584)), budget.available())

				// Normal physical completion still publishes the independently completed member.
				result, err := session.Finalize(context.Background(), nil)
				require.NoError(t, err)
				require.Len(t, tarTestCompleted(t, session, result), 1)
			})
		})
	}
}

func TestTarCapacityMissesAndUnknownSamplesKeepObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Neither a missed query nor repeated unknown values can replace the debited estimate.
		entered, release := make(chan struct{}), make(chan struct{})
		releaseQuery := sync.OnceFunc(func() { close(release) })
		options := tarCapacityTestOptions(100000)
		options.Interval = 5 * time.Second
		calls := 0
		options.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
			calls++
			if calls <= 5 {
				return nil, syscall.EBUSY
			}
			if calls <= 10 {
				sample := tarCapacityTestSample(0, tape.CapacityUnknown)
				sample.RemainingBytes = nil
				return sample, nil
			}
			if calls == 11 {
				close(entered)
				select {
				case <-release:
					return tarCapacityTestSample(10000, tape.CapacityEstimate), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, tape.ErrUnsupported
		}
		budget, err := newTarCapacityBudget(options, 4608)
		require.NoError(t, err)
		require.NoError(t, budget.reserve(1024))
		budget.start()
		t.Cleanup(func() { releaseQuery(); budget.stop() })
		stopped := make(chan struct{})
		go func() { budget.worker.Wait(); close(stopped) }()
		select {
		case <-entered:
		case <-stopped:
			t.Fatal("busy or unknown samples withdrew the observer before recovery")
		}
		require.Equal(t, uint64(100000-4608-1024), budget.available())

		// The successful replacement must still debit reservations admitted during its query.
		require.NoError(t, budget.reserve(512))
		releaseQuery()
		<-stopped
		require.Equal(t, 12, calls)
		require.Equal(t, uint64(10000-4608-1536), budget.available())
		budget.stop()
	})
}

func TestTarCapacityShutdownJoinsNativeObservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Cancellation stops admission; it cannot release an already issued native observation.
		entered, canceled, release := make(chan bool), make(chan struct{}), make(chan struct{})
		releaseQuery := sync.OnceFunc(func() { close(release) })
		options := tarTestOptions(t, false, 4096)
		options.Capacity = tarCapacityTestOptions(100000)
		options.Capacity.Interval = time.Hour
		options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
			_, deadline := ctx.Deadline()
			entered <- deadline
			<-ctx.Done()
			close(canceled)
			<-release
			return tarCapacityTestSample(0, tape.CapacityEstimate), nil
		}
		session, err := newTarTestWriteSession(&tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}}, options)
		require.NoError(t, err)
		budget := session.tape().capacity
		t.Cleanup(func() { releaseQuery(); budget.stop() })
		require.False(t, <-entered, "optional observations must not receive an artificial sample deadline")

		// WRITE proceeds while the native observation is pending, before any cancellation.
		writeTarPositionMember(t, session, "member", 3584)
		session.settle()
		require.Equal(t, 100000-budget.closure-uint64(tarRawSize(3584)), budget.available())
		done := make(chan struct{})
		var result *WriteResult
		go func() { result, err = session.Finalize(context.Background(), nil); close(done) }()
		<-canceled
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("Finalize released a native observation before it settled")
		default:
		}

		// A canceled query's nonnil sample cannot replenish or replace the settled write debit.
		releaseQuery()
		<-done
		require.NoError(t, err)
		require.Len(t, tarTestCompleted(t, session, result), 1)
		require.Equal(t, 100000-budget.closure-uint64(tarRawSize(3584)), budget.available())
	})
}

func TestTarCapacityWorkerStopsAtLatchedGateFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A failure that is not a local miss means the transport gate latched; the worker stops instead of
		// repeating the query on every interval.
		options := tarCapacityTestOptions(100000)
		options.Interval = time.Second
		calls := 0
		options.Observe = func(context.Context) (*tape.CapacitySample, error) {
			calls++
			return nil, &tape.UncertainError{Cause: errors.New("native failure")}
		}
		budget, err := newTarCapacityBudget(options, 4608)
		require.NoError(t, err)
		budget.start()
		stopped := make(chan struct{})
		go func() { budget.worker.Wait(); close(stopped) }()
		<-stopped
		time.Sleep(time.Minute)
		require.Equal(t, 1, calls)
		require.Equal(t, uint64(100000-4608), budget.available())
		budget.stop()
	})
}

// latchedGateTransport fails every command with the failure a Tape transport gate has latched.
type latchedGateTransport struct{ failure error }

func (t latchedGateTransport) Execute(context.Context, tape.Command) (tape.Response, error) {
	return tape.Response{}, t.failure
}
func (latchedGateTransport) Close() error { return nil }

func TestTarFinalizeCompletionFilemarkReportsLatchedGate(t *testing.T) {
	// A fatal capacity failure latches the transport gate; the completion filemark then reports it and
	// the Session is unusable instead of publishing the member.
	options := tarTestOptions(t, false, 4096)
	cleanups := 0
	options.Release = func(context.Context) error { cleanups++; return nil }
	failure := &tape.UncertainError{Cause: errors.New("capacity query failed")}
	records := tape.Records{Transport: latchedGateTransport{failure}, Mode: options.Mode, Timeout: time.Second}
	session, err := newTarTestWriteSession(tarFilemarkDevice{&tarTestDevice{}, records}, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "member", 3584)

	result, err := session.Finalize(context.Background(), nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.ErrorIs(t, err, tape.ErrUncertain)
	require.Equal(t, 1, cleanups)
}

// tarFilemarkDevice sends only the completion filemark through real Tape records.
type tarFilemarkDevice struct {
	*tarTestDevice
	records tape.Records
}

func (d tarFilemarkDevice) Filemarks(ctx context.Context, count uint32) error {
	return d.records.Filemarks(ctx, count)
}
