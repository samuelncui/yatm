package settings

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTapeNominalWrapBytes(t *testing.T) {
	// One wrap's bytes are the recorded density's native capacity over its wraps; unknown stays zero.
	require.InDelta(t, 18.75e9, TapeNominalWrapBytes(proto.Uint32(0x58)), 1)
	require.InDelta(t, 40000e9/472, TapeNominalWrapBytes(proto.Uint32(0x63)), 1)
	require.Zero(t, TapeNominalWrapBytes(nil))
	require.Zero(t, TapeNominalWrapBytes(proto.Uint32(0x99)))
}
