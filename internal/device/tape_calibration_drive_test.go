package device_test

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// calibrationTape is the Tape drive an attempt holds over the emulated drive.
func calibrationTape(t *testing.T) (*device.Tape, *tapetest.Drive) {
	t.Helper()
	fixture := tapetest.NewDrive()
	queue := device.NewQueue()
	tapes := device.NewTapes(queue, []string{"/dev/nst0"}, device.TapeScripts{}, t.TempDir())
	tapes.UseProvider(fixture)
	leases := queue.NewLeases()
	t.Cleanup(leases.Release)
	require.NoError(t, tapes.Acquire(context.Background(), leases, "/dev/nst0", nil))
	return tapes.Open(leases, "/dev/nst0", logrus.New()), fixture
}

func TestCalibrationDriveOpensAnyCartridge(t *testing.T) {
	ctx := context.Background()
	handle, fixture := calibrationTape(t)
	fixture.EjectOnUnload = true

	// A cartridge opens on the native path; Locate and Position use partition zero.
	drive, err := handle.OpenCalibrationDrive(ctx)
	require.NoError(t, err)
	require.Equal(t, "load", fixture.SecurityEvents[0])
	require.Empty(t, drive.Endpoints, "without a wrap map there is no endpoint to calibrate on")
	require.NoError(t, drive.Locate(ctx, 0))
	position, err := drive.Position(ctx)
	require.NoError(t, err)
	require.Zero(t, position)
	require.Len(t, fixture.LocateCommands, 1)
	require.NoError(t, drive.Finish(ctx))
	require.Equal(t, 1, fixture.Unloads)
	require.Equal(t, fixture.Opens, fixture.Closes)
	require.True(t, fixture.Ejected)

	// The next Calibration loads the ejected cartridge itself; its preparation failure unloads it.
	fixture.PositionUnsupported = true
	_, err = handle.OpenCalibrationDrive(ctx)
	require.ErrorContains(t, err, "READ POSITION/LOCATE")
	require.Equal(t, 2, fixture.Loads)
	require.Equal(t, 2, fixture.Unloads)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestCalibrationTestDataOverwritesFromBeginningOfTape(t *testing.T) {
	ctx := context.Background()
	handle, fixture := calibrationTape(t)
	fixture.Records = []tapetest.Record{{Data: []byte("old label")}, {Mark: true}, {Data: []byte("old member")}, {Mark: true}}
	fixture.Cursor = 3
	profile := entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096)

	// Whatever the cartridge held is replaced from the beginning by zero records; this drive then
	// reports no wrap map, so the Job cannot calibrate, and the failure unloads the cartridge.
	var reported []uint64
	_, err := handle.OpenCalibrationTestDrive(ctx, profile, 3*4096, func(bytes uint64, _ int) { reported = append(reported, bytes) })
	require.ErrorContains(t, err, "wrap endpoint map, which is unavailable")
	require.Equal(t, []uint64{3 * 4096}, reported)
	require.Len(t, fixture.Records, 3)
	for _, record := range fixture.Records {
		require.Equal(t, make([]byte, 4096), record.Data)
		require.False(t, record.Mark)
	}
	require.NotContains(t, fixture.WriteCompression, true, "test data is written with drive compression off")
	require.Equal(t, 1, fixture.Synchronizations)
	require.Zero(t, fixture.Filemarks)
	require.Equal(t, 1, fixture.Unloads)
	require.Equal(t, 1, fixture.Loads, "only the first descriptor loads")
	require.Equal(t, "load", fixture.SecurityEvents[0])
	require.Zero(t, fixture.BarcodeWrites)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestCalibrationCancelledWhileLoadingUnloadsTheCartridge(t *testing.T) {
	handle, fixture := calibrationTape(t)

	// The LOAD may have completed before the cancellation was seen; the cartridge is unloaded anyway.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := handle.OpenCalibrationDrive(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, fixture.Unloads)
	require.Equal(t, fixture.Opens, fixture.Closes)
}
