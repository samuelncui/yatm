package settings

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSelectTapeReadParametersByDensity(t *testing.T) {
	// The set for the loaded density applies; the drive, its write controls and the Media profile take no part.
	parameters := &entity.TapeReadParameters{
		AppliesTo: &entity.TapeReadApplicability{DensityCode: proto.Uint32(0)},
		Reading:   &entity.TapeReadTiming{BytesPerSecond: proto.Float64(90_000_000)},
	}
	other := proto.Clone(parameters).(*entity.TapeReadParameters)
	other.AppliesTo.DensityCode, other.SourceReference = proto.Uint32(0x58), "other density"
	settings := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0",
		Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadParameters: []*entity.TapeReadParameters{other, parameters}}},
	}}}
	loaded := func(density *uint32) *entity.InspectDeviceResponse {
		return &entity.InspectDeviceResponse{SerialNumber: proto.String("SN1"), Report: &entity.InspectDeviceResponse_Tape{
			Tape: &entity.TapeDeviceReport{DensityCode: density, FixedRecords: proto.Bool(true), RecordBytes: proto.Uint32(512)}}}
	}
	selected, source, reason := SelectTapeReadParameters(settings, "/dev/nst0", loaded(proto.Uint32(0)))
	require.Equal(t, "configured", source)
	require.Empty(t, reason)
	require.True(t, proto.Equal(parameters, selected))
	require.Nil(t, selected.Reading.FilemarkOverheadSeconds, "selection does not fill unmeasured action inputs")

	// Another density, an unknown density or another device uses the built-in values.
	for name, test := range map[string]struct {
		device  string
		density *uint32
	}{
		"other density":   {"/dev/nst0", proto.Uint32(0x46)},
		"unknown density": {"/dev/nst0", nil},
		"other device":    {"/dev/nst1", proto.Uint32(0x58)},
	} {
		t.Run(name, func(t *testing.T) {
			selected, source, reason := SelectTapeReadParameters(settings, test.device, loaded(test.density))
			require.Equal(t, "builtin", source)
			require.Empty(t, reason)
			require.True(t, proto.Equal(BuiltinTapeReadParametersFor(test.density), selected))
		})
	}

	// Without a Tape report no parameters are available.
	selected, source, reason = SelectTapeReadParameters(settings, "/dev/nst0", &entity.InspectDeviceResponse{})
	require.Nil(t, selected)
	require.Equal(t, "unavailable", source)
	require.NotEmpty(t, reason)
}
