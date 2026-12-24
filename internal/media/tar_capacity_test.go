package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func tarCapacityTestSample(remaining uint64, quality tape.CapacityQuality) *tape.CapacitySample {
	now := time.Now().Add(-time.Millisecond)
	return &tape.CapacitySample{IssuedAt: now, CompletedAt: now, RemainingBytes: &remaining, Quality: quality}
}

func tarCapacityTestOptions(remaining uint64) *TarCapacityOptions {
	return &TarCapacityOptions{Initial: tarCapacityTestSample(remaining, tape.CapacityEstimate)}
}

type tarCapacityTestDevice struct {
	*tarTestDevice
	afterIssue func()
}

func (d *tarCapacityTestDevice) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	if d.afterIssue != nil {
		d.afterIssue()
	}
	return d.tarTestDevice.Write(ctx, data)
}

func TestTarCapacityUsesObservedMetadataAndCapturedPAX(t *testing.T) {
	for _, pax := range []bool{false, true} {
		t.Run(fmt.Sprintf("pax=%t", pax), func(t *testing.T) {
			// A one-record member fits; observed payload/PAX larger than the Target hint does not.
			options := tarTestOptions(t, false, 4096)
			options.Capacity = tarCapacityTestOptions(4608 + 1024)
			if pax {
				options.Capacity = tarCapacityTestOptions(4608 + 2048)
			}
			device := &tarTestDevice{}
			session, err := newTarTestWriteSession(device, options)
			require.NoError(t, err)
			ref, err := session.Target("member", math.MaxInt64)
			require.NoError(t, err)
			metadata := transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 1}}}
			writer, err := ref.Content.Open(context.Background(), metadata)
			require.NoError(t, err)
			_, err = writer.Write([]byte{1})
			require.NoError(t, err)
			require.NoError(t, writer.Finish(nil))
			ref, err = session.Target("later", 0)
			require.NoError(t, err)
			metadata.Info = tarWritePositionInfo{tarTestInfo{name: "later", size: 1}}
			if pax {
				metadata.Xattrs = map[string][]byte{"user.large": make([]byte, 1500)}
			} else {
				metadata.Info = tarWritePositionInfo{tarTestInfo{name: "later", size: 8192}}
			}
			_, cause := ref.Content.Open(context.Background(), metadata)
			require.ErrorIs(t, cause, ErrTargetNoSpace)
			require.ErrorContains(t, cause, "want=")
			require.ErrorContains(t, cause, "quality=estimate")
			require.Zero(t, device.writes)

			// Cached refusal seals the buffered member with a real normal trailer and one mark.
			result, err := session.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.ErrorIs(t, result.Stop, ErrCapacityBoundary)
			require.Len(t, tarTestCompleted(t, session, result), 1)
			require.Equal(t, 1, device.writes)
			require.Equal(t, 1, device.marks)
			reader := tar.NewReader(bytes.NewReader(device.records[0].data))
			header, err := reader.Next()
			require.NoError(t, err)
			require.Equal(t, "member", header.Name)
			_, err = reader.Next()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestTarCapacityPackedMembersChargeSharedRecordsOnce(t *testing.T) {
	// Eight zero-length headers exactly fill one record; the last record is charged once.
	device := &tarTestDevice{}
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(4608 + 4096)
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	for i := range 8 {
		writeTarPositionMember(t, session, fmt.Sprintf("member%d", i), 0)
	}
	ref, err := session.Target("refused", 0)
	require.NoError(t, err)
	_, cause := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "refused"}}})
	require.ErrorIs(t, cause, ErrTargetNoSpace)
	result, err := session.Finalize(context.Background(), cause)
	require.NoError(t, err)
	require.Len(t, tarTestCompleted(t, session, result), 8)
	require.Equal(t, 2, device.writes)
	require.Equal(t, 1, device.marks)
}

func TestTarCapacityAbsoluteSamplesUseFullReturnsAndNewReservations(t *testing.T) {
	// Initial unknown permits baseline admission; only known full returns reduce the sampled debit.
	options := tarCapacityTestOptions(100000)
	options.Initial = nil
	budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(8192))
	budget.returned(4096)
	issue := uint64(4096)
	remaining := uint64(20000)
	sample := tarCapacityTestSample(remaining, tape.CapacityEstimate)
	// The response already arrived; a later admission still belongs to A until atomic publication.
	require.NoError(t, budget.reserve(1024))
	budget.publish(sample, issue)
	require.Equal(t, uint64(20000-4096-1024-4608), budget.available())

	// Repeated absolute observations do not debit prior, fully returned lifetime bytes again.
	budget.returned(4096)
	issue = 8192
	sample = tarCapacityTestSample(remaining, tape.CapacityEstimate)
	sample.IssuedAt = sample.IssuedAt.Add(time.Microsecond)
	sample.CompletedAt = sample.IssuedAt
	budget.publish(sample, issue)
	require.Equal(t, uint64(20000-1024-4608), budget.available())
	previous := budget.available()
	budget.publish(sample, issue)
	require.Equal(t, previous, budget.available())
}

func TestTarCapacityUnknownAndInvalidSamplesCannotCreateHeadroom(t *testing.T) {
	for name, change := range map[string]func(*tape.CapacitySample){
		"unknown":     func(s *tape.CapacitySample) { s.RemainingBytes = nil },
		"bad quality": func(s *tape.CapacitySample) { s.Quality = 255 },
	} {
		t.Run(name, func(t *testing.T) {
			options := tarCapacityTestOptions(10000)
			options.Initial = nil
			budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
			require.NoError(t, err)
			sample := tarCapacityTestSample(100000, tape.CapacityEstimate)
			change(sample)
			budget.publish(sample, 0)
			require.False(t, budget.known)
			require.NoError(t, budget.reserve(1000000))
		})
	}
}

func TestTarCapacityPendingObserverDoesNotBlockAdmissionOrWrite(t *testing.T) {
	// An observer paused before actual command issue owns no data lane or admission lock.
	started := make(chan struct{})
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(100000)
	options.Capacity.Interval = time.Hour
	options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	device := &tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}}
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	<-started
	writeTarPositionMember(t, session, "member", 3584)
	require.Equal(t, 1, device.writes)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Nil(t, result.Stop)
	require.Len(t, tarTestCompleted(t, session, result), 1)
}

func TestTarCapacityObserverPublicationIncludesOverlappingAdmissions(t *testing.T) {
	// Hold a query after issue; the writer may admit another buffered member before publication.
	allowIssue, issued, respond := make(chan struct{}), make(chan struct{}), make(chan struct{})
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(100000)
	options.Capacity.Interval = time.Hour
	options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
		select {
		case <-allowIssue:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		close(issued)
		select {
		case <-respond:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return tarCapacityTestSample(10000, tape.CapacityEstimate), nil
	}
	device := &tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}}
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	writeTarPositionMember(t, session, "first", 1)
	close(allowIssue)
	<-issued
	writeTarPositionMember(t, session, "second", 1)
	close(respond)
	budget := session.tarWriteSession.capacity
	require.Eventually(t, func() bool {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.available() == 10000-1024-1024-4608
	}, time.Second, time.Millisecond)
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tarTestCompleted(t, session, result), 2)
}

func TestTarCapacityPositiveBudgetCannotOverrideWriteWarning(t *testing.T) {
	// Real WRITE warning suppresses all later data, even though cached capacity remains positive.
	device := &tarTestDevice{warningAt: 1}
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(100000)
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	ref, err := session.Target("member", 3584)
	require.NoError(t, err)
	writer, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 3584}}})
	require.NoError(t, err)
	_, cause := writer.Write(make([]byte, 3584))
	require.ErrorIs(t, cause, tape.ErrEarlyWarning)
	_ = writer.Finish(cause)
	require.Equal(t, uint64(4096), session.tarWriteSession.capacity.reservedBytes)
	require.Equal(t, uint64(4096), session.tarWriteSession.capacity.reservedBytes)
	ref, err = session.Target("later", 1)
	require.NoError(t, err)
	_, err = ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "later", size: 1}}})
	require.ErrorIs(t, err, tape.ErrEarlyWarning)
	result, err := session.Finalize(context.Background(), cause)
	require.NoError(t, err)
	require.ErrorIs(t, result.Stop, tape.ErrEarlyWarning)
	require.Equal(t, 1, device.writes)
	require.Equal(t, 1, device.marks)
}

func TestTarCapacityIssuedObserverDoesNotBlockWrite(t *testing.T) {
	// A synthetic independent query stays issued while a complete WRITE returns on its own lane.
	issued, respond := make(chan struct{}), make(chan struct{})
	device := &tarCapacityTestDevice{tarTestDevice: &tarTestDevice{}}
	options := tarTestOptions(t, false, 4096)
	options.Capacity = tarCapacityTestOptions(100000)
	options.Capacity.Interval = time.Hour
	options.Capacity.Observe = func(ctx context.Context) (*tape.CapacitySample, error) {
		close(issued)
		select {
		case <-respond:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return tarCapacityTestSample(10000, tape.CapacityEstimate), nil
	}
	session, err := newTarTestWriteSession(device, options)
	require.NoError(t, err)
	<-issued
	ref, err := session.Target("member", 3584)
	require.NoError(t, err)
	writer, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarWritePositionInfo{tarTestInfo{name: "member", size: 3584}}})
	require.NoError(t, err)

	// The query's start prefix excludes this return even if the device already reflected its bytes.
	done := make(chan error, 1)
	go func() { _, err := writer.Write(make([]byte, 3584)); done <- err }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("WRITE waited for held capacity query")
	}
	require.NoError(t, writer.Finish(nil))
	budget := session.tarWriteSession.capacity
	budget.mu.Lock()
	returned := budget.returnedBytes
	budget.mu.Unlock()
	require.Equal(t, uint64(4096), returned)
	close(respond)
	require.Eventually(t, func() bool {
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.available() == 10000-4096-4608
	}, time.Second, time.Millisecond)

	// Normal shutdown joins the held observer before flushing the remaining standard trailer.
	result, err := session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, tarTestCompleted(t, session, result), 1)
}

func TestTarCapacityRefreshFailureRetainsDebitedBudget(t *testing.T) {
	for _, failure := range []error{tape.ErrUnsupported, tape.ErrMalformed, errors.New("observation unavailable")} {
		t.Run(failure.Error(), func(t *testing.T) {
			// Optional counter failures never replenish cached space; unknown failures remain fatal.
			returned := make(chan struct{})
			options := tarCapacityTestOptions(10000)
			options.Interval = time.Hour
			options.Observe = func(_ context.Context) (*tape.CapacitySample, error) {
				close(returned)
				return nil, failure
			}
			budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
			require.NoError(t, err)
			require.NoError(t, budget.reserve(1024))
			before := budget.available()
			budget.start()
			<-returned
			budget.stop()
			require.Equal(t, before, budget.available())
		})
	}
}

func TestTarCapacityFailedReservationsAreNotCharged(t *testing.T) {
	// A refused reservation leaves the admitted work unchanged.
	options := tarCapacityTestOptions(10000)
	budget, err := newTarCapacityBudget(options, tape.RecordMode{MaximumBytes: 4096}, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(1024))
	before := budget.reservedBytes
	require.ErrorIs(t, budget.reserve(10000), ErrTargetNoSpace)
	require.Equal(t, before, budget.reservedBytes)
}
