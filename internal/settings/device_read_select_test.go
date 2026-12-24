package settings

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func selectionFixture() (*entity.TapeReadParameters, *entity.InspectDeviceResponse) {
	return &entity.TapeReadParameters{
			AppliesTo: &entity.TapeReadApplicability{DriveSerial: proto.String("SN1"), DensityCode: proto.Uint32(0)},
			Reading:   &entity.TapeReadTiming{BytesPerSecond: proto.Float64(90_000_000)},
		}, &entity.InspectDeviceResponse{SerialNumber: proto.String("SN1"), Firmware: proto.String("0001"),
			Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{DensityCode: proto.Uint32(0)}}}
}

func TestSelectTapeReadParametersByDensityAndDriveSerial(t *testing.T) {
	// The set for the loaded density applies; current write controls and the Media profile take no part.
	parameters, report := selectionFixture()
	report.GetTape().FixedRecords = proto.Bool(true)
	report.GetTape().RecordBytes = proto.Uint32(512)
	other := proto.Clone(parameters).(*entity.TapeReadParameters)
	other.AppliesTo.DensityCode, other.SourceReference = proto.Uint32(0x58), "other density"
	settings := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
		Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadParameters: []*entity.TapeReadParameters{other, parameters}}},
	}}}
	selected, source, reason := SelectTapeReadParameters(settings, "/dev/nst0", report)
	require.Equal(t, "configured", source)
	require.Empty(t, reason)
	require.True(t, proto.Equal(parameters, selected))
	require.Nil(t, selected.Reading.FilemarkOverheadSeconds, "selection does not fill unmeasured action inputs")

	// A set without a drive serial applies to any drive.
	parameters.AppliesTo.DriveSerial = nil
	report.SerialNumber = nil
	_, source, reason = SelectTapeReadParameters(settings, "/dev/nst0", report)
	require.Equal(t, "configured", source)
	require.Empty(t, reason)

	// Another drive serial, another density or an unknown density uses the built-in values.
	for name, change := range map[string]func(*entity.InspectDeviceResponse){
		"different serial": func(r *entity.InspectDeviceResponse) {
			parameters.AppliesTo.DriveSerial = proto.String("SN1")
			r.SerialNumber = proto.String("SN2")
		},
		"unknown serial": func(r *entity.InspectDeviceResponse) {
			parameters.AppliesTo.DriveSerial = proto.String("SN1")
			r.SerialNumber = nil
		},
		"other density":   func(r *entity.InspectDeviceResponse) { r.GetTape().DensityCode = proto.Uint32(0x46) },
		"unknown density": func(r *entity.InspectDeviceResponse) { r.GetTape().DensityCode = nil },
	} {
		t.Run(name, func(t *testing.T) {
			_, report := selectionFixture()
			parameters.AppliesTo.DriveSerial = nil
			change(report)
			selected, source, reason := SelectTapeReadParameters(settings, "/dev/nst0", report)
			require.Equal(t, "builtin", source)
			require.True(t, proto.Equal(BuiltinTapeReadParametersFor(report.GetTape().DensityCode), selected))
			if parameters.AppliesTo.DriveSerial != nil {
				require.Contains(t, reason, "drive serial")
			} else {
				require.Empty(t, reason)
			}
		})
	}

	// Without a Tape report no parameters are available.
	selected, source, reason = SelectTapeReadParameters(settings, "/dev/nst0", &entity.InspectDeviceResponse{})
	require.Nil(t, selected)
	require.Equal(t, "unavailable", source)
	require.NotEmpty(t, reason)
}
