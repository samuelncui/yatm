package executor

import (
	"context"
	"os"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/stretchr/testify/require"
)

func TestListDevicesReportsTapesThenDiscsAndKeepsKindsApart(t *testing.T) {
	exe := New(nil, nil, nil, []string{"/dev/nst0"}, Paths{}, Scripts{}, nil)
	exe.useDiscs(devicepkg.DiscScripts{}, os.DevNull)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })

	// Tape entries come first; a Disc entry reports its kind.
	listed := exe.ListDevices()
	require.Len(t, listed, 2)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_TAPE, listed[0].Kind)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_DISC, listed[1].Kind)

	// A Tape drive is rejected by the Disc acquisition, and a Disc device by the Tape acquisition.
	_, _, err := exe.discs.TryAcquire("/dev/nst0")
	require.ErrorContains(t, err, "not configured")
	_, _, err = exe.tapes.TryAcquire(os.DevNull)
	require.ErrorContains(t, err, "not configured")
	require.ErrorContains(t, exe.AcquireTapeDevice(context.Background(), 1, os.DevNull, nil), "not configured")
	_, err = exe.InspectDevice(context.Background(), os.DevNull)
	require.ErrorContains(t, err, "Tape device is not configured")
}
