package media

import (
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/stretchr/testify/require"
)

// tarTestClosure is what a write reserves for the end of its Tape file: the end blocks' frame and a
// skippable frame that runs through one more full record.
func tarTestClosure(options TarSessionOptions) uint64 {
	return framedOptions(options).EndBound() + uint64(options.Mode.MaximumBytes) + compression.MinPaddingBytes - 1
}

// tarTestBound is what admission reserves for a member opened by openTarTestMember.
func tarTestBound(t *testing.T, options TarSessionOptions, name string, size int) uint64 {
	t.Helper()
	bound, err := framedOptions(options).Bound(framedtar.Header{Name: name, Info: tarWritePositionInfo{tarTestInfo{name: name, size: int64(size)}}})
	require.NoError(t, err)
	return bound
}

func framedOptions(options TarSessionOptions) framedtar.Options {
	if options.Compression == nil {
		return framedtar.Options{}
	}
	return framedtar.Options{Rule: options.Compression.Rule, Stream: options.Compression.Stream}
}

func TestTarCapacityClosureReserveCoversTheEnd(t *testing.T) {
	for _, algorithm := range tarTestChoices {
		for _, mode := range []tape.RecordMode{{MaximumBytes: 4096}, {MaximumBytes: 4096, FixedBytes: 4096}, {MaximumBytes: 512}, {MaximumBytes: 4 << 20}} {
			// Both record modes fill the final record, which the reserve covers with the end blocks.
			options := tarChoiceOptions(t, mode.FixedBytes != 0, mode.MaximumBytes, algorithm)
			options.Capacity = tarCapacityTestOptions(100000000)
			session, err := newTarTestWriteSession(&tarTestDevice{}, options)
			require.NoError(t, err)
			require.Equal(t, tarTestClosure(options), session.tape().capacity.closure)
			require.Greater(t, session.tape().capacity.closure, uint64(1024+mode.MaximumBytes))
			_, err = session.Finalize(t.Context(), nil)
			require.NoError(t, err)
		}
	}
}
