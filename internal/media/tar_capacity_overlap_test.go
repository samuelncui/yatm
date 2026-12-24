package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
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
		return tarCapacityTestSample(10000, tape.CapacityEstimate), nil
	}
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	ref, err := session.Target("member", 3584)
	require.NoError(t, err)
	writer, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 3584}}})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := writer.Write(make([]byte, 3584)); done <- err }()
	<-granted

	// Publication must debit the entire reserved member, rather than omit the pre-syscall WRITE.
	budget := session.tarWriteSession.capacity
	require.Eventually(t, func() bool {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.available() == 10000-4096-4608 && budget.returnedBytes == 0
	}, time.Second, time.Millisecond)
	close(releaseWrite)
	require.NoError(t, <-done)
	require.NoError(t, writer.Finish(nil))
	device.afterIssue = nil
	budget.mu.Lock()
	returned, available := budget.returnedBytes, budget.available()
	budget.mu.Unlock()
	require.Equal(t, uint64(4096), returned)
	require.Equal(t, uint64(10000-4096-4608), available, "later full return must not replenish an overlapping sample")

	// Normal completion still flushes the trailer and publishes exactly the completed member.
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
			budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
			require.NoError(t, err)
			require.NoError(t, budget.reserve(8192))
			device := &tarCapacityResultDevice{tarTestDevice: &tarTestDevice{}, result: tc.result, err: tc.err}
			session := &tarWriteSession{device: device, buffer: make([]byte, 4096), capacity: budget}
			err = session.writeRecord()
			if tc.full {
				require.Equal(t, uint64(4096), budget.returnedBytes)
				require.Equal(t, uint64(4096), budget.returnedBytes)
				require.Equal(t, uint64(4096), session.accepted)
			} else {
				require.Zero(t, budget.returnedBytes)
				require.Zero(t, budget.returnedBytes)
				require.Zero(t, session.accepted)
			}
			if tc.name == "full" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				require.Error(t, session.unusable)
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
			budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
			require.NoError(t, err)
			require.NoError(t, budget.reserve(8192))
			budget.returned(4096)
			sample := tarCapacityTestSample(tc.remaining, tape.CapacityEstimate)
			budget.publish(sample, tc.captured)
			require.Equal(t, tc.want, budget.available())
		})
	}
}
