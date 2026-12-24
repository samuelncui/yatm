package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestTarCapacityInFlightWriteCannotAdvanceFullReturnPrefix(t *testing.T) {
	// Pause a WRITE before its synthetic native completion.
	granted, releaseWrite := make(chan struct{}), make(chan struct{})
	device := &tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}, afterIssue: func() {
		close(granted)
		<-releaseWrite
	}}
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(100000)
	options.Capacity.Interval = time.Hour
	options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
		// This query starts while the WRITE is in flight; none of it is yet known accepted.
		select {
		case <-granted:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return tarCapacityTestSample(20000, tape.CapacityEstimate), nil
	}
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "member", 3584)
	<-granted

	// Publication must debit the entire reserved member, rather than omit the pre-syscall WRITE.
	budget, bound := session.tape().capacity, tarTestBound(t, options, "member", 3584)
	require.Eventually(t, func() bool {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.available() == 20000-bound-budget.closure && budget.returnedBytes == 0
	}, time.Second, time.Millisecond)
	close(releaseWrite)
	session.settle()
	device.afterIssue = nil
	budget.mu.Lock()
	returned, available := budget.returnedBytes, budget.available()
	budget.mu.Unlock()
	require.Equal(t, uint64(4096), returned)
	require.Equal(t, 20000-uint64(tarRawSize(3584))-budget.closure, available, "later full return must not replenish an overlapping sample")

	// Normal completion still writes the end blocks and publishes exactly the completed member.
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tarTestCompleted(t, session, result), 1)
}

type tarCapacityResultDevice struct {
	*tarTestDevice
	result tape.RecordResult
	err    error
}

func (d *tarCapacityResultDevice) Write(context.Context, []byte) (tape.RecordResult, error) {
	return d.result, d.err
}

func TestTarCapacityOnlyKnownFullReturnedRecordsAdvancePrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result tape.RecordResult
		err    error
		full   bool
	}{
		{"full", tape.RecordResult{Bytes: 4096, AcceptedKnown: true}, nil, true},
		{"full with error", tape.RecordResult{Bytes: 4096, AcceptedKnown: true}, errors.New("write failure"), true},
		{"partial", tape.RecordResult{Bytes: 2048, AcceptedKnown: true}, nil, false},
		{"unknown", tape.RecordResult{Bytes: 4096}, nil, false},
		{"zero", tape.RecordResult{AcceptedKnown: true}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Exercise the live return-side path without starting an unrelated background worker.
			options := tarCapacityTestOptions(100000)
			options.Interval = time.Hour
			options.Observe = func(context.Context) (*tape.CapacitySample, error) { return nil, nil }
			budget, err := newTarCapacityBudget(options, 4608)
			require.NoError(t, err)
			require.NoError(t, budget.reserve(8192))
			device := &tarCapacityResultDevice{tarTestDevice: &tarTestDevice{}, result: tc.result, err: tc.err}
			object := &tapeObject{device: device, capacity: budget}
			err = object.writeRecord(context.Background(), make([]byte, 4096))
			if tc.full {
				require.Equal(t, uint64(4096), budget.returnedBytes)
				require.Equal(t, uint64(4096), object.accepted)
			} else {
				require.Zero(t, budget.returnedBytes)
				require.Zero(t, object.accepted)
			}
			if tc.name == "full" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Error(t, object.unusable)
			}
		})
	}
}

func TestTarCapacityOverlapSaturatesWithoutReclaimingInFlightWrites(t *testing.T) {
	for _, tc := range []struct {
		name                string
		remaining, captured uint64
		want                uint64
	}{
		{"known return before query", 20000, 4096, 20000 - 4096 - 4608},
		{"return during query", 20000, 0, 20000 - 8192 - 4608},
		{"small sample", 100, 0, 0},
		{"large sample", 1 << 52, 0, 1<<52 - 8192 - 4608},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The returned prefix may grow after capture; publication still subtracts the captured K.
			options := tarCapacityTestOptions(100000)
			options.Initial = nil
			budget, err := newTarCapacityBudget(options, 4608)
			require.NoError(t, err)
			require.NoError(t, budget.reserve(8192))
			budget.returned(4096)
			sample := tarCapacityTestSample(tc.remaining, tape.CapacityEstimate)
			budget.publish(sample, tc.captured)
			require.Equal(t, tc.want, budget.available())
		})
	}
}
