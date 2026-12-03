package media

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckIdentityMatchesTheIdentityAlone(t *testing.T) {
	require.NoError(t, checkIdentity("ABC001", "ABC001"))
	require.ErrorContains(t, checkIdentity("ABC002", "ABC001"), `expected="ABC001" loaded="ABC002"`)
	require.ErrorContains(t, checkIdentity("", "ABC001"), `reports no identity, expected="ABC001"`)
}
