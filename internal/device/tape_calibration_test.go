package device

import (
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/stretchr/testify/require"
)

func TestCalibrationPartition(t *testing.T) {
	// A tar cartridge has one partition; an LTFS one calibrates in its data partition, which begins at wrap 4.
	tar := []tape.WrapEndpoint{{Wrap: 0, Object: 36752}, {Wrap: 1, Object: 55768}}
	endpoints, err := calibrationPartition(tar)
	require.NoError(t, err)
	require.Equal(t, tar, endpoints)
	ltfs := []tape.WrapEndpoint{{Wrap: 0, Object: 12},
		{Partition: 1, Wrap: 4, Object: 1000}, {Partition: 1, Wrap: 5, Object: 2000}, {Partition: 1, Wrap: 6, Object: 2500}}
	endpoints, err = calibrationPartition(ltfs)
	require.NoError(t, err)
	require.Equal(t, ltfs[1:], endpoints)

	// The sequence assumes a forward first wrap and contiguous, growing boundaries.
	_, err = calibrationPartition([]tape.WrapEndpoint{{Wrap: 1, Object: 10}, {Wrap: 2, Object: 20}})
	require.ErrorContains(t, err, "forward wrap")
	_, err = calibrationPartition([]tape.WrapEndpoint{{Wrap: 0, Object: 10}, {Wrap: 2, Object: 20}})
	require.ErrorContains(t, err, "not contiguous")
	_, err = calibrationPartition([]tape.WrapEndpoint{{Wrap: 0, Object: 10}, {Wrap: 1, Object: 10}})
	require.ErrorContains(t, err, "empty or reversed")
}
