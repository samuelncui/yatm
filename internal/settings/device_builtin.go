package settings

import (
	"fmt"
	"math"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/lto"
	"google.golang.org/protobuf/proto"
)

// The terms that no maker publishes come from the fixed calibration sequence on one HP LTO-5 drive, and the
// LTFS unmount time is the mean LTFS tail beyond a rewind and unload. They are times of the drive's mechanics,
// so they serve every format; the lengths, rates and rewind times that they are combined with are those of the
// format. The research document lists the measurements and compares them with published times.
const (
	TapeSeedBaseSeconds             = 6.15
	tapeSeedApproachReversalSeconds = 4.78
	tapeSeedLTFSUnmountSeconds      = 12.61
	// tapeSeedSeekShare is the time to pass one wrap at seek speed as a share of the published full rewind.
	tapeSeedSeekShare = 93.3 / 96
	// tapeSeedStreamingSeconds is how long the drive goes on reading toward a target rather than position to it.
	tapeSeedStreamingSeconds = 888.8e6 / 140e6

	tapeCalibratedDensity = 0x58
)

// TapeNominalWrapBytes is the native capacity of one wrap of the recorded density, or zero when the
// density is unreported or unknown.
func TapeNominalWrapBytes(densityCode *uint32) float64 {
	format := tapeFormat(densityCode)
	if format == nil {
		return 0
	}
	return format.WrapBytes()
}

func tapeFormat(densityCode *uint32) *lto.Format {
	if densityCode == nil {
		return nil
	}
	return lto.ByDensity(*densityCode)
}

// BuiltinTapeReadParameters returns the built-in set for every LTO format, ordered by density code, as read
// planning would use it for a cartridge of that density.
func BuiltinTapeReadParameters() []*entity.TapeReadParameters {
	values := make([]*entity.TapeReadParameters, len(lto.Formats))
	for i := range lto.Formats {
		values[i] = BuiltinTapeReadParametersFor(proto.Uint32(lto.Formats[i].DensityCode))
	}
	return values
}

// BuiltinTapeReadParametersFor returns the built-in values for one recorded density. An absent or unknown
// density has none: nothing says how long its tape is or how fast it moves.
func BuiltinTapeReadParametersFor(densityCode *uint32) *entity.TapeReadParameters {
	parameters := &entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{}}
	if densityCode != nil {
		parameters.AppliesTo.DensityCode = proto.Uint32(*densityCode)
	}
	format := tapeFormat(densityCode)
	if format == nil {
		return parameters
	}

	parameters.Geometry = &entity.TapeReadGeometry{NominalWraps: proto.Uint32(uint32(format.Wraps))}
	parameters.Positioning = &entity.TapeReadPositioning{
		BaseSeconds: proto.Float64(TapeSeedBaseSeconds), ApproachReversalSeconds: proto.Float64(tapeSeedApproachReversalSeconds),
		// Hundredths of a second, as a Calibration stores its times.
		SeekSecondsPerWrap: proto.Float64(math.Round(format.RewindSeconds*tapeSeedSeekShare*100) / 100),
		StreamingBytes:     proto.Uint64(uint64(format.BytesPerSecond * tapeSeedStreamingSeconds)),
	}
	parameters.Reading = &entity.TapeReadTiming{BytesPerSecond: proto.Float64(format.BytesPerSecond)}
	parameters.Completion = &entity.TapeReadCompletion{FullSpanSeconds: proto.Float64(format.RewindSeconds),
		FixedSeconds: proto.Float64(format.UnloadSeconds), LtfsUnmountSeconds: proto.Float64(tapeSeedLTFSUnmountSeconds)}
	parameters.SourceReference = TapeBuiltinSourceReference(*densityCode)
	return parameters
}

// TapeBuiltinSourceReference says where the built-in values of a known density come from.
func TapeBuiltinSourceReference(densityCode uint32) string {
	if densityCode == tapeCalibratedDensity {
		return "built-in (HP LTO-5 calibration sequence)"
	}
	return fmt.Sprintf("built-in (%s specifications and HP LTO-5 calibration sequence)", lto.ByDensity(densityCode).Name)
}
