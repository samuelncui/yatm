package device

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestDiscDeviceAdmissionAndListing(t *testing.T) {
	queue := NewQueue()
	discs := NewDiscs(queue, []string{os.DevNull}, DiscScripts{}, t.TempDir())

	// A Disc entry reports its kind and lease state.
	listed := discs.List(context.Background())
	require.Len(t, listed, 1)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_DISC, listed[0].Kind)
	require.False(t, listed[0].Busy)
	release, acquired, err := discs.TryAcquire(os.DevNull)
	require.NoError(t, err)
	require.True(t, acquired)
	_, acquired, err = discs.TryAcquire(os.DevNull)
	require.NoError(t, err)
	require.False(t, acquired)
	require.True(t, discs.List(context.Background())[0].Busy)
	require.Equal(t, "Disc device is in use", discs.List(context.Background())[0].Detail)
	release()
	require.False(t, discs.List(context.Background())[0].Busy)

	// An unconfigured path is rejected by the Disc acquisition.
	_, _, err = discs.TryAcquire("/dev/nst0")
	require.ErrorContains(t, err, "not configured")
	require.ErrorContains(t, discs.Acquire(context.Background(), queue.NewLeases(), "/dev/nst0", nil), "not configured")
	_, err = discs.Inspect(context.Background(), "/dev/nst0")
	require.ErrorContains(t, err, "Disc device is not configured")
	_, err = discs.Inspect(context.Background(), "")
	require.ErrorIs(t, err, ErrInvalidInput)
	require.ErrorContains(t, err, "inspect Disc device is empty")
}

func TestDiscDeviceAttemptQueueAndRetention(t *testing.T) {
	queue := NewQueue()
	discs := NewDiscs(queue, []string{os.DevNull}, DiscScripts{}, t.TempDir())
	first, second := queue.NewLeases(), queue.NewLeases()
	require.NoError(t, discs.Acquire(context.Background(), first, os.DevNull, nil))
	require.NoError(t, discs.Acquire(context.Background(), first, os.DevNull, func() { t.Error("one attempt must not queue behind itself") }))

	// Another attempt queues and is cancelable.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	waiting := make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- discs.Acquire(ctx, second, os.DevNull, func() { close(waiting) }) }()
	<-waiting
	cancel()
	require.Error(t, <-result)

	// A retained device stays unavailable after its attempt ends.
	discs.Open(first, os.DevNull, nil).keepUnavailable()
	first.Release()
	summary := discs.List(context.Background())[0]
	require.True(t, summary.Busy)
	require.Equal(t, "YATM could not release this device after a failure. Check the device. Then restart the service.", summary.Detail)
}

func TestDiscResourceSharesOneLeaseAcrossSpellings(t *testing.T) {
	real := filepath.Join(t.TempDir(), "sr0")
	require.NoError(t, os.WriteFile(real, nil, 0o600))
	link := filepath.Join(t.TempDir(), "cdrom")
	require.NoError(t, os.Symlink(real, link))
	discs := NewDiscs(NewQueue(), []string{real, link}, DiscScripts{}, t.TempDir())

	release, acquired, err := discs.TryAcquire(link)
	require.NoError(t, err)
	require.True(t, acquired)
	_, acquired, err = discs.TryAcquire(real)
	require.NoError(t, err)
	require.False(t, acquired)
	for _, summary := range discs.List(context.Background()) {
		require.True(t, summary.Busy, summary.Device)
	}
	release()
}
