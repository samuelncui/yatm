package executor

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/lto"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestBuiltinTarReadParametersUseLoadedMediaDensity(t *testing.T) {
	// The same newer drive may read an older formatted cartridge; its name cannot choose geometry.
	_, report, _ := tarReadParametersFixture()
	report.Model = proto.String("ULT3580-TD9")
	for _, format := range lto.Formats {
		report.GetTape().DensityCode = proto.Uint32(format.DensityCode)
		parameters := settingspkg.BuiltinTapeReadParametersFor(report.GetTape().DensityCode)
		require.NoError(t, settingspkg.ValidateTapeReadParameters(parameters))
		require.Equal(t, format.DensityCode, parameters.AppliesTo.GetDensityCode())
		require.EqualValues(t, format.Wraps, parameters.Geometry.GetNominalWraps())
		require.Equal(t, format.BytesPerSecond, parameters.Reading.GetBytesPerSecond())
		require.Nil(t, parameters.Reading.FilemarkOverheadSeconds)
		require.Equal(t, format.RewindSeconds, parameters.Completion.GetFullSpanSeconds())
		require.Contains(t, parameters.SourceReference, format.Name)
	}
}

func TestBuiltinTarReadParametersKeepTheCalibratedTerms(t *testing.T) {
	// The terms that are combined with a format's length and rate give back what the LTO-5 drive measured.
	parameters := settingspkg.BuiltinTapeReadParametersFor(proto.Uint32(0x58))
	require.InDelta(t, 93.3, parameters.Positioning.GetSeekSecondsPerWrap(), 1e-9)
	require.InDelta(t, 888.8e6, parameters.Positioning.GetStreamingBytes(), 1)
	require.Equal(t, 19.0, parameters.Completion.GetFixedSeconds())
}

func TestBuiltinTapeReadParametersListPlanningValuesForEveryLayout(t *testing.T) {
	// The listed sets are exactly what read planning selects for a cartridge of each density without a configured set.
	_, report, _ := tarReadParametersFixture()
	listed := settingspkg.BuiltinTapeReadParameters()
	require.Len(t, listed, len(lto.Formats))
	previous := -1
	for _, parameters := range listed {
		density := parameters.GetAppliesTo().GetDensityCode()
		require.Greater(t, int(density), previous, "ordered by density code")
		previous = int(density)
		require.Nil(t, parameters.GetAppliesTo().DriveSerial)
		require.Equal(t, settingspkg.TapeBuiltinSourceReference(density), parameters.SourceReference)
		report.GetTape().DensityCode = proto.Uint32(density)
		planned, source, _ := settingspkg.SelectTapeReadParameters(&entity.DeviceSettings{}, "/dev/nst0", report)
		require.Equal(t, "builtin", source)
		require.True(t, proto.Equal(planned, parameters), "density 0x%x", density)
	}
}

func TestBuiltinTarReadParametersPreserveUnknownFactsAndInputs(t *testing.T) {
	// A known media density still permits a generic empirical prior when the vendor/model is unknown.
	_, report, _ := tarReadParametersFixture()
	report.GetTape().DensityCode = proto.Uint32(0x58)
	originalReport := proto.Clone(report)
	parameters := settingspkg.BuiltinTapeReadParametersFor(report.GetTape().DensityCode)
	require.NotNil(t, parameters.Positioning.SeekSecondsPerWrap)
	*parameters.AppliesTo.DensityCode = 0x60
	require.True(t, proto.Equal(originalReport, report))

	// An absent or unrecognized density borrows neither the layout nor the times of an LTO format.
	report.GetTape().DensityCode = nil
	parameters = settingspkg.BuiltinTapeReadParametersFor(report.GetTape().DensityCode)
	require.Nil(t, parameters.AppliesTo.DensityCode)
	require.True(t, proto.Equal(&entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{}}, parameters))
	report.GetTape().DensityCode = proto.Uint32(0xee)
	parameters = settingspkg.BuiltinTapeReadParametersFor(report.GetTape().DensityCode)
	require.True(t, proto.Equal(&entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{DensityCode: proto.Uint32(0xee)}}, parameters))
}
