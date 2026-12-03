package media

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func ltfsAttributeValues() map[string][]byte {
	return map[string][]byte{
		"ltfs.volumeBlocksize": []byte("262144"), "ltfs.volumeCompression": []byte("false"),
		"ltfs.indexLocation": []byte("a:8"), "ltfs.partitionMap": []byte("I:a,D:b"),
	}
}

func ltfsPlanParameters() *entity.TapeReadParameters {
	return &entity.TapeReadParameters{
		Geometry: &entity.TapeReadGeometry{NominalWraps: proto.Uint32(8)},
		Positioning: &entity.TapeReadPositioning{BaseSeconds: proto.Float64(0),
			ApproachReversalSeconds: proto.Float64(0), SeekSecondsPerWrap: proto.Float64(10)},
		Reading: &entity.TapeReadTiming{BytesPerSecond: proto.Float64(1e9), FilemarkOverheadSeconds: proto.Float64(0)},
	}
}

func TestLTFSReadFactsUseConventionalPartitionMap(t *testing.T) {
	values := ltfsAttributeValues()
	var calls []string
	facts, err := readLTFSReadFacts(t.Context(), func(name string, limit int) ([]byte, error) {
		calls = append(calls, name)
		require.LessOrEqual(t, len(values[name]), limit)
		return values[name], nil
	})
	require.NoError(t, err)
	require.Equal(t, uint32(262144), facts.blockBytes)
	require.Equal(t, map[string]uint32{"a": 0, "b": 1}, facts.partitions)
	require.Equal(t, "a", facts.indexSymbol)
	require.Equal(t, "b", facts.dataSymbol)
	require.Len(t, calls, 3)
}

func TestLTFSReadFactsRejectUnsupportedObservations(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(map[string][]byte)
		want string
	}{
		{"compressed label", func(v map[string][]byte) { v["ltfs.volumeCompression"] = []byte("true") }, "compression"},
		{"missing compression", func(v map[string][]byte) { delete(v, "ltfs.volumeCompression") }, "compression"},
		{"block size absent", func(v map[string][]byte) { delete(v, "ltfs.volumeBlocksize") }, "block size"},
		{"reversed partition map", func(v map[string][]byte) { v["ltfs.partitionMap"] = []byte("I:b,D:a") }, "convention"},
		{"other partition letters", func(v map[string][]byte) { v["ltfs.partitionMap"] = []byte("I:z,D:q") }, "convention"},
	} {
		t.Run(test.name, func(t *testing.T) {
			values := ltfsAttributeValues()
			test.edit(values)
			_, err := readLTFSReadFacts(t.Context(), func(name string, _ int) ([]byte, error) { return values[name], nil })
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestLTFSReadDataEndUsesBoundDataEODRatherThanIndexStart(t *testing.T) {
	values := ltfsAttributeValues()
	facts, err := readLTFSReadFacts(t.Context(), func(name string, _ int) ([]byte, error) { return values[name], nil })
	require.NoError(t, err)
	value := &tapePositionMap{EOD: map[uint32]uint64{0: 14, 1: 200}}
	reads := 0
	end, reason := ltfsReadDataEnd(facts, value, func(name string, limit int) ([]byte, error) {
		reads++
		require.Equal(t, "ltfs.indexLocation", name, "never read the mutating ltfs.sync attribute")
		require.Equal(t, 128, limit)
		return values[name], nil
	})
	require.Empty(t, reason)
	require.Equal(t, 1, reads)
	require.Equal(t, &entity.TapeBytePosition{Partition: 1, LogicalObject: 200}, end)

	for _, test := range []struct {
		name     string
		location string
		err      error
		edit     func(*tapePositionMap)
	}{
		{name: "missing attribute", err: errors.New("unsupported")},
		{name: "Index currently on DP", location: "b:180"},
		{name: "invalid Index pointer", location: "a:not-a-block"},
		{name: "zero Index pointer", location: "a:0"},
		{name: "unknown DP EOD", location: "a:8", edit: func(v *tapePositionMap) { delete(v.EOD, 1) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			copy := &tapePositionMap{EOD: maps.Clone(value.EOD)}
			if test.edit != nil {
				test.edit(copy)
			}
			end, reason := ltfsReadDataEnd(facts, copy, func(string, int) ([]byte, error) {
				return []byte(test.location), test.err
			})
			require.Nil(t, end)
			require.NotEmpty(t, reason)
		})
	}
}

func TestLTFSReadPositionMapKeepsPartitionCoverageAndIndexOwner(t *testing.T) {
	// The data partition supplies a full-wrap scale; a short Index partition has no invented denominator.
	parameters := ltfsPlanParameters()
	facts := &ltfsReadFacts{}
	endpoints := []tape.WrapEndpoint{{Partition: 0, Object: 100}, {Partition: 0, Wrap: 1, Object: 180},
		{Partition: 1, Wrap: 4, Object: 8}}
	value, reason := ltfsReadPositionMap(parameters, facts, endpoints, "A3/1F/45")
	require.NotNil(t, value, reason)
	require.Equal(t, uint64(100), *value.Wraps[1].EstimatedSpanObjects)
	require.Nil(t, value.Wraps[2].EstimatedSpanObjects)
	require.Equal(t, uint64(180), value.EOD[0])
	model, reason := tapeReadCostModel(parameters, 262144, value, func() bool { return true }, 6.15)
	require.NotNil(t, model, reason)
	_, known := model.AccessScore(&entity.TapeBytePosition{}, &entity.TapeBytePosition{LogicalObject: 180})
	require.True(t, known)
	_, known = model.AccessScore(&entity.TapeBytePosition{}, &entity.TapeBytePosition{LogicalObject: 181})
	require.False(t, known, "an estimated partial denominator cannot extend actual EOD")
	_, known = model.AccessScore(&entity.TapeBytePosition{Partition: 1}, &entity.TapeBytePosition{Partition: 1, LogicalObject: 1})
	require.False(t, known, "a partition with no complete wrap retains unknown coverage")

	// Without current reported wraps the Session has no map and keeps LOGICAL order.
	missing, reason := ltfsReadPositionMap(parameters, facts, nil, "")
	require.Nil(t, missing)
	require.NotEmpty(t, reason)
}

func TestLTFSReadPositionMapRefusesUnequalFullWraps(t *testing.T) {
	// One full wrap holding 1% more objects than the others, as many short blocks do, refuses the map.
	parameters := ltfsPlanParameters()
	parameters.Geometry.NominalWraps = proto.Uint32(80)
	facts := &ltfsReadFacts{}
	endpoints := []tape.WrapEndpoint{{Partition: 1, Wrap: 4, Object: 10000}, {Partition: 1, Wrap: 5, Object: 20000},
		{Partition: 1, Wrap: 6, Object: 30100}, {Partition: 1, Wrap: 7, Object: 35000}}
	value, reason := ltfsReadPositionMap(parameters, facts, endpoints, "A3/1F/45")
	require.Nil(t, value)
	require.Contains(t, reason, "unequal object counts")

	// Within half a percent of the median the map stays.
	endpoints[2].Object = 30049
	value, reason = ltfsReadPositionMap(parameters, facts, endpoints, "A3/1F/45")
	require.NotNil(t, value, reason)
}

func TestLTFSReadPositionMapKeepsTheCartridgeDirectoryIntervals(t *testing.T) {
	// A count of N objects ends at N, preserving the last partial wrap and partition binding.
	data, err := os.ReadFile("../device/tape/testdata/cm/hp-lto5-directory-v4-endpoints.json")
	require.NoError(t, err)
	var endpoints []tape.WrapEndpoint
	require.NoError(t, json.Unmarshal(data, &endpoints))
	parameters := ltfsPlanParameters()
	parameters.Geometry.NominalWraps = proto.Uint32(80)

	value, reason := ltfsReadPositionMap(parameters, &ltfsReadFacts{}, endpoints, "Independently captured endpoints")
	require.NotNil(t, value, reason)
	require.Equal(t, uint64(36765), *value.Wraps[1].Endpoint)
	require.Equal(t, uint64(786468), value.EOD[1])
	model, reason := tapeReadCostModel(parameters, 262144, value, func() bool { return true }, 6.15)
	require.NotNil(t, model, reason)
}
