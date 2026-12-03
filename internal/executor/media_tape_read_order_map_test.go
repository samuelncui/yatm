package executor

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
)

func TestLTFSCartridgeDirectoryUsesTheSameConfirmedIntervals(t *testing.T) {
	// Acquire the captured CM through the actual Device fallback, with REOWP unavailable.
	data, err := os.ReadFile("../device/tape/testdata/cm/hp-lto5-directory-v4.bin")
	require.NoError(t, err)
	provider := &tapetest.MapDrive{ReportingDrive: &tapetest.ReportingDrive{Drive: tapetest.NewDrive()}, CM: data, Partitions: 2}
	identity, err := provider.Resolve("/dev/nst0")
	require.NoError(t, err)
	transport, err := provider.Open(identity)
	require.NoError(t, err)
	device, err := tape.NewDevice(t.Context(), identity, transport)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, device.Cleanup(t.Context())) })
	geometry, err := device.Geometry(t.Context())
	require.NoError(t, err)
	require.Len(t, geometry.Endpoints, 23)
	require.Equal(t, 3, provider.CMCalls)

	// The Device fallback reports the same intervals as the independently captured endpoints, with no
	// extra query while a map is priced from them.
	expectedData, err := os.ReadFile("../device/tape/testdata/cm/hp-lto5-directory-v4-endpoints.json")
	require.NoError(t, err)
	var expectedEndpoints []tape.WrapEndpoint
	require.NoError(t, json.Unmarshal(expectedData, &expectedEndpoints))
	require.Equal(t, expectedEndpoints, geometry.Endpoints)
	require.Equal(t, 3, provider.CMCalls)
}
