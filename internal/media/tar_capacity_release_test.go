package media

import (
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestTarCapacityReleaseCreditsUnwrittenBound(t *testing.T) {
	// A member reserves a compression bound; once its actual size is known the rest is reusable.
	mode := tape.RecordMode{MaximumBytes: 4096}
	budget, err := newTarCapacityBudget(tarCapacityTestOptions(20000), mode, nil)
	require.NoError(t, err)
	start := budget.available()
	require.NoError(t, budget.reserve(8192))
	afterBound := budget.available()
	require.Equal(t, start-(8192), afterBound)

	// Releasing all but one record of the bound credits the cost of the records no longer needed.
	require.NoError(t, budget.release(8192-1024))
	require.Equal(t, start-(1024), budget.available())
	require.Equal(t, uint64(1024), budget.reservedBytes)

	// The credited space admits a reservation that needs 12192 cost units, more than the 10336 left
	// while the whole bound was still reserved.
	require.Less(t, afterBound, uint64(12192))
	require.NoError(t, budget.reserve(12000))
}

func TestTarCapacityReleaseKeepsAcceptedBytesDebited(t *testing.T) {
	mode := tape.RecordMode{MaximumBytes: 4096}
	budget, err := newTarCapacityBudget(tarCapacityTestOptions(100000), mode, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(8192))
	budget.returned(4096)

	// Accepted bytes cannot be released, and an invalid release leaves the budget unchanged.
	available, reserved := budget.available(), budget.reservedBytes
	require.Error(t, budget.release(4097))
	require.Equal(t, available, budget.available())
	require.Equal(t, reserved, budget.reservedBytes)
	require.NoError(t, budget.release(4096))
	require.Equal(t, budget.returnedBytes, budget.reservedBytes)
}

func TestTarCapacityReleaseWithoutSample(t *testing.T) {
	// An unknown budget only lowers its reservation.
	mode := tape.RecordMode{MaximumBytes: 4096}
	budget, err := newTarCapacityBudget(&TarCapacityOptions{}, mode, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(8192))
	require.NoError(t, budget.release(4096))
	require.False(t, budget.known)
	require.Equal(t, uint64(4096), budget.reservedBytes)

	require.NoError(t, (*tarCapacityBudget)(nil).release(1))
}

func TestTarCapacityPublishAfterReleaseDebitsOutstandingOnly(t *testing.T) {
	// A later sample deducts only reservations still outstanding after the release.
	mode := tape.RecordMode{MaximumBytes: 4096}
	budget, err := newTarCapacityBudget(tarCapacityTestOptions(100000), mode, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(8192))
	require.NoError(t, budget.release(4096))
	require.True(t, budget.publish(tarCapacityTestSample(50000, tape.CapacityEstimate), 0))
	require.Equal(t, uint64(50000)-(4096)-budget.closure, budget.available())
}

func TestTarCapacityReleasePaysClampedShortfallFirst(t *testing.T) {
	// Reservations admitted before the first sample can exceed it; the sample clamps the budget to
	// zero, and a later release must first pay that shortfall instead of crediting phantom space.
	mode := tape.RecordMode{MaximumBytes: 4096}
	budget, err := newTarCapacityBudget(&TarCapacityOptions{}, mode, nil)
	require.NoError(t, err)
	require.NoError(t, budget.reserve(16384))
	require.True(t, budget.publish(tarCapacityTestSample(10000, tape.CapacityEstimate), 0))
	require.Zero(t, budget.available())

	// The true balance after each release is the sample minus the outstanding cost and the closure.
	balance := func() int64 { return 10000 - int64(budget.reservedBytes) - int64(budget.closure) }
	require.NoError(t, budget.release(4096))
	require.Negative(t, balance())
	require.Zero(t, budget.available(), "a release smaller than the shortfall credits nothing")
	require.NoError(t, budget.release(8192))
	require.Positive(t, balance())
	require.Equal(t, uint64(balance()), budget.available())
}
