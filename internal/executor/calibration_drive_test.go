package executor

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func calibrationFixtureMedia(barcode string) *library.Media {
	return &library.Media{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: barcode,
		Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")}
}

func TestCalibrationTestDataRefusesRegisteredBarcode(t *testing.T) {
	ctx := context.Background()
	exe, _, fixture, jobID := tarFactoryFixture(t)
	require.NoError(t, exe.AcquireTapeDevice(ctx, jobID, "/dev/nst0", nil))
	_, err := exe.Lib().CreateMedia(ctx, calibrationFixtureMedia("ABC001"))
	require.NoError(t, err)
	fixture.Records = []tapetest.Record{{Data: []byte("label")}, {Mark: true}}

	_, err = exe.writeCalibrationTestData(ctx, jobID, "/dev/nst0",
		entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), 4096, logrus.New())
	require.ErrorContains(t, err, "Media in the Library and test data would overwrite it")
	require.Zero(t, fixture.Writes)
	require.Zero(t, fixture.Unloads, "a refused registered cartridge stays loaded")
	require.Len(t, fixture.Records, 2)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestCalibrationTestDataGuardUsesTheConfiguredReadinfo(t *testing.T) {
	ctx := context.Background()
	profile := entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096)

	// The registered identity comes from readinfo, whatever the cartridge memory barcode says.
	exe, _, fixture, jobID := tarFactoryFixture(t)
	require.NoError(t, exe.AcquireTapeDevice(ctx, jobID, "/dev/nst0", nil))
	_, err := exe.Lib().CreateMedia(ctx, calibrationFixtureMedia("XYZ999"))
	require.NoError(t, err)
	require.NotEqual(t, "XYZ999", fixture.Barcode)
	require.NoError(t, os.WriteFile(fixture.IdentityFile, []byte(`{"identity":"XYZ999"}`), 0o600))
	_, err = exe.writeCalibrationTestData(ctx, jobID, "/dev/nst0", profile, 4096, logrus.New())
	require.ErrorContains(t, err, "Media in the Library and test data would overwrite it")
	require.Zero(t, fixture.Writes)

	// A cartridge that readinfo cannot identify is not overwritten.
	exe, _, fixture, jobID = tarFactoryFixture(t)
	require.NoError(t, exe.AcquireTapeDevice(ctx, jobID, "/dev/nst0", nil))
	require.NoError(t, os.WriteFile(fixture.IdentityFile, []byte(`not json`), 0o600))
	_, err = exe.writeCalibrationTestData(ctx, jobID, "/dev/nst0", profile, 4096, logrus.New())
	require.ErrorContains(t, err, "decode tape info failed")
	require.Zero(t, fixture.Writes)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestCalibrationTestDataLogsItsWrite(t *testing.T) {
	ctx := context.Background()
	exe, _, fixture, jobID := tarFactoryFixture(t)
	fixture.LogPage = func(page byte) []byte {
		if page != 0x0c {
			return nil
		}
		return tapetest.LogPage(page, map[uint16][]byte{1: {0, 0, 0, 5, 0x57, 0xd8, 0, 0}, 4: {0, 0, 0x5f, 0xb4}})
	}
	exe.UseTapes(fixture.Scripts, &tapetest.MapDrive{ReportingDrive: &tapetest.ReportingDrive{Drive: fixture},
		Endpoints: []tape.WrapEndpoint{{Wrap: 0, Object: 1}, {Wrap: 1, Object: 2}, {Wrap: 2, Object: 3}}})
	require.NoError(t, exe.AcquireTapeDevice(ctx, jobID, "/dev/nst0", nil))
	var log bytes.Buffer
	logger := logrus.New()
	logger.SetOutput(&log)

	// The write from the beginning of tape took what is recorded, 24.5 GB for 22.9 GB of data.
	drive, err := exe.writeCalibrationTestData(ctx, jobID, "/dev/nst0", entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), 3*4096, logger)
	require.NoError(t, err)
	require.Equal(t, "ABC001", drive.Barcode(ctx))
	require.NoError(t, drive.Finish(ctx))
	require.Contains(t, log.String(), "Tape write ended")
	for _, field := range []string{"barcode=ABC001", "drive_serial=SN1", "data_bytes=22948610048", "used_bytes=24500000000", "extra_capacity_percent=6.8", "quality=above_limit"} {
		require.Contains(t, log.String(), field)
	}
	require.Equal(t, 1, fixture.Unloads)
}
