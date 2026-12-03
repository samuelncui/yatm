package media

import (
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestTarCapacityClosureReservePadsTheFinalRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode tape.RecordMode
		want uint64
	}{
		{"variable padded", tape.RecordMode{MaximumBytes: 4096}, 4608},
		{"fixed padded", tape.RecordMode{MaximumBytes: 4096, FixedBytes: 4096}, 4608},
		{"variable blocks", tape.RecordMode{MaximumBytes: 512}, 1024},
		{"fixed blocks", tape.RecordMode{MaximumBytes: 512, FixedBytes: 512}, 1024},
		{"large variable", tape.RecordMode{MaximumBytes: 16*1024*1024 - 512}, 16 * 1024 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both record modes pad the final record, which the reserve covers with the end blocks.
			budget, err := newTarCapacityBudget(tarCapacityTestOptions(100000000), tc.mode, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, budget.closure)
		})
	}
}
