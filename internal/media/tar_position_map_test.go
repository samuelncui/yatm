package media

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// tarSeedBaseSeconds is the built-in base positioning time that floors a model's minimum gain.
const tarSeedBaseSeconds = 6.15

// tarLTO5Parameters are the built-in read parameters of an LTO-5 cartridge.
func tarLTO5Parameters() *entity.TapeReadParameters {
	return &entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{DensityCode: proto.Uint32(0x58)},
		Geometry: &entity.TapeReadGeometry{NominalWraps: proto.Uint32(80)},
		Positioning: &entity.TapeReadPositioning{BaseSeconds: proto.Float64(tarSeedBaseSeconds), ApproachReversalSeconds: proto.Float64(4.78),
			SeekSecondsPerWrap: proto.Float64(93.3), StreamingBytes: proto.Uint64(888.8e6)},
		Reading: &entity.TapeReadTiming{BytesPerSecond: proto.Float64(140e6)},
		Completion: &entity.TapeReadCompletion{FullSpanSeconds: proto.Float64(96), FixedSeconds: proto.Float64(19),
			LtfsUnmountSeconds: proto.Float64(12.61)}}
}

// tarReadParametersFixture returns the read parameters, drive report and tar format of one test cartridge.
func tarReadParametersFixture() (*entity.TapeReadParameters, *entity.InspectDeviceResponse, *entity.TarFormat) {
	return &entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{
			DriveSerial: proto.String("SN1"), DensityCode: proto.Uint32(0),
		}, Reading: &entity.TapeReadTiming{BytesPerSecond: proto.Float64(90_000_000)},
			Completion: &entity.TapeReadCompletion{FullSpanSeconds: proto.Float64(10), FixedSeconds: proto.Float64(0)}},
		&entity.InspectDeviceResponse{SerialNumber: proto.String("SN1"), Firmware: proto.String("0001"),
			Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{DensityCode: proto.Uint32(0)}}},
		entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144)
}

func tarNormalizedParameters() *entity.TapeReadParameters {
	parameters, _, _ := tarReadParametersFixture()
	parameters.Geometry = &entity.TapeReadGeometry{NominalWraps: proto.Uint32(8)}
	parameters.Positioning = &entity.TapeReadPositioning{BaseSeconds: proto.Float64(0),
		ApproachReversalSeconds: proto.Float64(0), SeekSecondsPerWrap: proto.Float64(10)}
	parameters.Reading = &entity.TapeReadTiming{BytesPerSecond: proto.Float64(1e9), FilemarkOverheadSeconds: proto.Float64(0)}
	return parameters
}

func tarTestReadModel(parameters *entity.TapeReadParameters, profile *entity.TarFormat,
	geometry *tape.WrapMap,
) (*ReadCostModel, string) {
	// Tests use the same derived traversal and cost compiler as a read Session.
	model, _, reason := tarReadCostModel(parameters, profile, geometry, func() bool { return true }, tarSeedBaseSeconds)
	return model, reason
}

func tarReadModelMap(t *testing.T, endpoints []tape.WrapEndpoint) (*tape.WrapMap, func() error) {
	t.Helper()
	provider := &tapetest.MapDrive{ReportingDrive: &tapetest.ReportingDrive{Drive: tapetest.NewDrive()}, Endpoints: endpoints}
	identity, err := provider.Resolve("/dev/nst0")
	require.NoError(t, err)
	transport, err := provider.Open(identity)
	require.NoError(t, err)
	device, err := tape.NewDevice(context.Background(), identity, transport)
	require.NoError(t, err)
	cleanup := sync.OnceValue(func() error { return device.Cleanup(context.Background()) })
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	geometry, err := device.Geometry(context.Background())
	require.NoError(t, err)
	return geometry, cleanup
}

func TestTarPositionMapBelongsToTheCurrentReport(t *testing.T) {
	// A current report supplies this Session's map; the model requires both lifetimes.
	_, _, profile := tarReadParametersFixture()
	unchanged := proto.Clone(profile)
	geometry, cleanup := tarReadModelMap(t, []tape.WrapEndpoint{{Object: 10}, {Wrap: 1, Object: 20}, {Wrap: 2, Object: 24}})
	parameters := tarNormalizedParameters()
	live := new(atomic.Bool)
	live.Store(true)
	model, observed, reason := tarReadCostModel(parameters, profile, geometry, live.Load, tarSeedBaseSeconds)
	require.NotNil(t, model, reason)
	require.NotNil(t, observed)
	require.Equal(t, uint64(24), observed.EOD[0])
	require.True(t, proto.Equal(unchanged, profile))
	score, known := model.AccessScore(&entity.TapeBytePosition{LogicalObject: 24}, &entity.TapeBytePosition{LogicalObject: 20})
	require.True(t, known)
	require.Equal(t, float64(4), score)
	_, known = model.AccessScore(&entity.TapeBytePosition{LogicalObject: 20}, &entity.TapeBytePosition{LogicalObject: 25})
	require.False(t, known, "the map never extends actual EOD")
	live.Store(false)
	require.False(t, model.Valid())
	live.Store(true)
	require.NoError(t, cleanup())
	require.False(t, model.Valid(), "the report's lifetime remains required")

	// Capturing geometry does not require complete timing inputs and cannot turn absence into invented estimates.
	current, _ := tarReadModelMap(t, []tape.WrapEndpoint{{Object: 10}, {Wrap: 1, Object: 20}, {Wrap: 2, Object: 22}})
	parameters.Positioning = nil
	model, observed, reason = tarReadCostModel(parameters, profile, current, live.Load, tarSeedBaseSeconds)
	require.Nil(t, model)
	require.NotNil(t, observed)
	require.NotEmpty(t, reason)
}

func TestTarPositionMapRejectsUnusableCurrentReports(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*entity.TapeReadParameters, *tape.WrapMap)
	}{
		{"current wrap gap", func(_ *entity.TapeReadParameters, current *tape.WrapMap) {
			current.Endpoints[1].Wrap = 3
		}},
		{"other partition", func(_ *entity.TapeReadParameters, current *tape.WrapMap) {
			current.Endpoints[1].Partition = 1
		}},
		{"reversed appended tail", func(_ *entity.TapeReadParameters, current *tape.WrapMap) {
			current.Endpoints = append(current.Endpoints, tape.WrapEndpoint{Wrap: 3, Object: 24})
		}},
		{"missing nominal layout", func(parameters *entity.TapeReadParameters, _ *tape.WrapMap) {
			parameters.Geometry = nil
		}},
		{"explicit invalid nominal layout", func(parameters *entity.TapeReadParameters, _ *tape.WrapMap) {
			parameters.Geometry = &entity.TapeReadGeometry{NominalWraps: proto.Uint32(7)}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			parameters := tarNormalizedParameters()
			_, _, profile := tarReadParametersFixture()
			current, _ := tarReadModelMap(t, []tape.WrapEndpoint{{Object: 10}, {Wrap: 1, Object: 20}, {Wrap: 2, Object: 24}})
			test.change(parameters, current)
			model, capture, reason := tarReadCostModel(parameters, profile, current, func() bool { return true }, tarSeedBaseSeconds)
			require.Nil(t, model)
			require.Nil(t, capture)
			require.NotEmpty(t, reason)
		})
	}
}

func TestTarPositionMapNoReportPreservesFallback(t *testing.T) {
	_, _, profile := tarReadParametersFixture()
	model, capture, reason := tarReadCostModel(tarNormalizedParameters(), profile, nil, func() bool { return true }, tarSeedBaseSeconds)
	require.Nil(t, model)
	require.Nil(t, capture)
	require.NotEmpty(t, reason)
}

func TestTarReadModelCompilesObservedCoverageAndPartialMedian(t *testing.T) {
	for _, test := range []struct {
		name      string
		endpoints []uint64
		from, to  uint64
		seconds   float64
	}{
		// Moves behind the head or across the midpoint price the seek-speed span.
		{"full record", []uint64{10, 20, 24}, 9, 0, 9},
		{"short final coverage", []uint64{10, 20, 24}, 24, 20, 4},
		{"even median", []uint64{10, 30, 33}, 33, 30, 2},
		{"long final constrained denominator", []uint64{10, 20, 45}, 20, 45, 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoints := make([]tape.WrapEndpoint, len(test.endpoints))
			for index, object := range test.endpoints {
				endpoints[index] = tape.WrapEndpoint{Wrap: uint32(index), Object: object}
			}
			geometry, cleanup := tarReadModelMap(t, endpoints)
			parameters, _, profile := tarReadParametersFixture()
			parameters = tarNormalizedParameters()
			model, reason := tarTestReadModel(parameters, profile, geometry)
			require.NotNil(t, model, reason)
			point := func(object uint64) *entity.TapeBytePosition { return &entity.TapeBytePosition{LogicalObject: object} }
			score, known := model.AccessScore(point(test.from), point(test.to))
			require.True(t, known)
			require.InDelta(t, test.seconds, score, 1e-12)
			last := test.endpoints[len(test.endpoints)-1]
			_, known = model.AccessScore(point(test.from), point(last))
			require.True(t, known, "EOD is a valid host-next endpoint")
			_, known = model.AccessScore(point(test.from), point(last+1))
			require.False(t, known, "an estimated denominator never extends observed coverage")
			require.Equal(t, endpoints, geometry.Endpoints, "compilation cannot rewrite observed objects")
			require.NoError(t, cleanup())
			require.False(t, model.Valid(), "cleanup invalidates the exact map bound into the model")
		})
	}
}

func TestTarReadModelMapsBuffer(t *testing.T) {
	// The buffer converts to whole records; a read-speed locate uses the positioning intercept.
	geometry, _ := tarReadModelMap(t, []tape.WrapEndpoint{{Wrap: 0, Object: 10}, {Wrap: 1, Object: 20}, {Wrap: 2, Object: 24}})
	_, _, profile := tarReadParametersFixture()
	parameters := tarNormalizedParameters()
	parameters.Positioning.BaseSeconds = proto.Float64(7)
	parameters.Positioning.StreamingBytes = proto.Uint64(2*262144 + 1)
	point := func(object uint64) *entity.TapeBytePosition { return &entity.TapeBytePosition{LogicalObject: object} }
	model, reason := tarTestReadModel(parameters, profile, geometry)
	require.NotNil(t, model, reason)
	score, known := model.AccessScore(point(1), point(3))
	require.True(t, known)
	require.InDelta(t, 2*262144/1e9, score, 1e-12)
	score, known = model.AccessScore(point(1), point(4))
	require.True(t, known)
	require.InDelta(t, 7+3*262144/1e9, score, 1e-12)

	// The minimum gain is the applied base time, floored at the built-in one.
	require.Equal(t, 7*time.Second, model.MinimumGain())
	parameters.Positioning.BaseSeconds = proto.Float64(0)
	model, reason = tarTestReadModel(parameters, profile, geometry)
	require.NotNil(t, model, reason)
	require.Equal(t, time.Duration(tarSeedBaseSeconds*float64(time.Second)), model.MinimumGain())
	parameters.Positioning.BaseSeconds = proto.Float64(7)

	// A motionless wrap change pays no approach reversal.
	parameters.Positioning.ApproachReversalSeconds = proto.Float64(5)
	model, reason = tarTestReadModel(parameters, profile, geometry)
	require.NotNil(t, model, reason)
	score, known = model.AccessScore(point(8), point(12))
	require.True(t, known)
	require.InDelta(t, 7, score, 1e-12)
}

func TestTarReadModelIncompleteInputsPreserveFallback(t *testing.T) {
	geometry, _ := tarReadModelMap(t, []tape.WrapEndpoint{{Object: 10}, {Wrap: 1, Object: 20}, {Wrap: 2, Object: 24}})
	for name, change := range map[string]func(*entity.TapeReadParameters, *entity.TarFormat, *tape.WrapMap){
		"missing coefficient": func(p *entity.TapeReadParameters, _ *entity.TarFormat, _ *tape.WrapMap) {
			p.Positioning.ApproachReversalSeconds = nil
		},
		"missing units": func(p *entity.TapeReadParameters, _ *entity.TarFormat, _ *tape.WrapMap) {
			p.Positioning.SeekSecondsPerWrap = nil
		},
		"missing read rate": func(p *entity.TapeReadParameters, _ *entity.TarFormat, _ *tape.WrapMap) {
			p.Reading.BytesPerSecond = nil
		},
		"unknown layout": func(p *entity.TapeReadParameters, _ *entity.TarFormat, _ *tape.WrapMap) {
			p.Geometry.NominalWraps = nil
		},
		"nonuniform bands": func(p *entity.TapeReadParameters, _ *entity.TarFormat, _ *tape.WrapMap) {
			p.Geometry.NominalWraps = proto.Uint32(7)
		},
		"too many descriptors": func(p *entity.TapeReadParameters, _ *entity.TarFormat, g *tape.WrapMap) {
			p.Geometry.NominalWraps = proto.Uint32(4)
			g.Endpoints = append(g.Endpoints, tape.WrapEndpoint{Wrap: 3, Object: 29}, tape.WrapEndpoint{Wrap: 4, Object: 34})
		},
		"wrap gap": func(_ *entity.TapeReadParameters, _ *entity.TarFormat, g *tape.WrapMap) {
			g.Endpoints[1].Wrap = 3
		},
		"other partition": func(_ *entity.TapeReadParameters, _ *entity.TarFormat, g *tape.WrapMap) {
			g.Endpoints[1].Partition = 1
		},
		"no full interval": func(_ *entity.TapeReadParameters, _ *entity.TarFormat, g *tape.WrapMap) {
			g.Endpoints = g.Endpoints[:1]
		},
		"empty final interval": func(_ *entity.TapeReadParameters, _ *entity.TarFormat, g *tape.WrapMap) {
			g.Endpoints[2].Object = 20
		},
	} {
		t.Run(name, func(t *testing.T) {
			parameters := tarNormalizedParameters()
			_, _, profile := tarReadParametersFixture()
			copied := *geometry
			copied.Endpoints = append([]tape.WrapEndpoint(nil), geometry.Endpoints...)
			change(parameters, profile, &copied)
			model, reason := tarTestReadModel(parameters, profile, &copied)
			require.Nil(t, model)
			require.NotEmpty(t, reason)
		})
	}
}

func TestTarReadModelRequiresKnownRecords(t *testing.T) {
	// The written Media profile withholds linear interpolation when its record policy is unknown.
	_, _, profile := tarReadParametersFixture()
	parameters := tarLTO5Parameters()
	geometry, _ := tarReadModelMap(t, []tape.WrapEndpoint{{Wrap: 0, Object: 99}, {Wrap: 1, Object: 189}, {Wrap: 2, Object: 240}})
	for name, change := range map[string]func(*entity.TarFormat){
		"unknown record mode": func(p *entity.TarFormat) { p.RecordMode = entity.TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED.Enum() },
		"unknown record size": func(p *entity.TarFormat) { p.RecordBytes = proto.Uint32(0) },
	} {
		changed := proto.Clone(profile).(*entity.TarFormat)
		change(changed)
		model, reason := tarTestReadModel(parameters, changed, geometry)
		require.Nil(t, model, name)
		require.Contains(t, reason, "known written record size", name)
	}
	model, reason := tarTestReadModel(parameters, profile, geometry)
	require.NotNil(t, model, reason)
}

func TestBuiltinTarReadParametersCompileUsefulObservedPositioning(t *testing.T) {
	// Real compiler boundaries consume independently supplied reported objects, never nominal-capacity division.
	_, _, profile := tarReadParametersFixture()
	parameters := tarLTO5Parameters()
	geometry, cleanup := tarReadModelMap(t, []tape.WrapEndpoint{
		{Wrap: 0, Object: 99}, {Wrap: 1, Object: 189}, {Wrap: 2, Object: 240},
	})
	model, reason := tarTestReadModel(parameters, profile, geometry)
	require.NotNil(t, model, reason)
	// A move behind the head is never within the streaming distance.
	score, known := model.AccessScore(&entity.TapeBytePosition{LogicalObject: 170}, &entity.TapeBytePosition{LogicalObject: 1})
	require.True(t, known)
	require.Positive(t, score)
	_, known = model.AccessScore(&entity.TapeBytePosition{LogicalObject: 1}, &entity.TapeBytePosition{LogicalObject: 241})
	require.False(t, known, "nominal geometry cannot extend the actual EOD")

	// Cleanup must invalidate the exact observed map even for a reusable source-backed parameter table.
	require.NoError(t, cleanup())
	require.False(t, model.Valid())
}
