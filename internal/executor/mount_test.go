//go:build linux || darwin || freebsd

package executor

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMountedBelowReadsTheMountTable(t *testing.T) {
	// The root contains every other mount point; a fresh directory contains none.
	mounted, err := MountedBelow("/")
	require.NoError(t, err)
	require.True(t, mounted)
	mounted, err = MountedBelow(t.TempDir())
	require.NoError(t, err)
	require.False(t, mounted)
}
