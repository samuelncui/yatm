package tape

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnevenWrap(t *testing.T) {
	for name, test := range map[string]struct {
		lengths []uint64
		uneven  int
	}{
		"no full wrap":         {uneven: -1},
		"one full wrap":        {lengths: []uint64{100}, uneven: -1},
		"at the lower bound":   {lengths: []uint64{35820, 36000, 36000}, uneven: -1},
		"below the bound":      {lengths: []uint64{35819, 36000, 36000}, uneven: 0},
		"at the upper bound":   {lengths: []uint64{36000, 36000, 36180}, uneven: -1},
		"above the bound":      {lengths: []uint64{36000, 36000, 36181}, uneven: 2},
		"rewritten first four": {lengths: []uint64{27930, 30502, 30502, 30502, 36749, 36749, 36749, 36749, 36749}, uneven: 0},
		"two different wraps":  {lengths: []uint64{27930, 30502}, uneven: 0},
	} {
		t.Run(name, func(t *testing.T) { require.Equal(t, test.uneven, UnevenWrap(test.lengths)) })
	}
}

func TestRecordedWrapsAreEven(t *testing.T) {
	for _, name := range []string{"hp-lto5-directory-v4-endpoints.json", "hp-lto5-single-partition-v4-endpoints.json"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("testdata/cm/" + name)
			require.NoError(t, err)
			var endpoints []WrapEndpoint
			require.NoError(t, json.Unmarshal(data, &endpoints))

			// Every partition of a healthy cartridge passes, and its partial last wrap is not counted.
			partitions := make(map[uint32][]WrapEndpoint)
			for _, endpoint := range endpoints {
				partitions[endpoint.Partition] = append(partitions[endpoint.Partition], endpoint)
			}
			for partition, endpoints := range partitions {
				lengths := FullWraps(endpoints)
				require.Len(t, lengths, len(endpoints)-1)
				require.Equal(t, -1, UnevenWrap(lengths), "partition %d: %v", partition, lengths)
			}
		})
	}
}
