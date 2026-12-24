package lto

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormatsAreComplete(t *testing.T) {
	// A row that lacks a value would silently price a Tape or draw a layout with zero.
	previous := uint32(0)
	for _, format := range Formats {
		require.Greater(t, format.DensityCode, previous, format.Name)
		previous = format.DensityCode
		require.Zero(t, format.Wraps%Bands, format.Name)
		for name, value := range map[string]float64{
			"capacity": format.NativeBytes, "ratio": format.CompressionRatio, "wraps": float64(format.Wraps), "tracks": float64(format.Tracks),
			"partitions": float64(format.Partitions), "rate": format.BytesPerSecond, "rewind": format.RewindSeconds, "unload": format.UnloadSeconds,
		} {
			require.Positive(t, value, "%s of %s", name, format.Name)
		}
		require.GreaterOrEqual(t, format.FullHeightBytesPerSecond, format.BytesPerSecond, format.Name)
		require.Equal(t, format.Name, ByDensity(format.DensityCode).Name)
	}
	require.Nil(t, ByDensity(0x99))
}
