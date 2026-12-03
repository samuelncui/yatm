package entity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateVolumeIdentity(t *testing.T) {
	// Any filesystem ID a disk reports is one path component, not only a UUID.
	for _, identity := range []string{"9ef04c80-e054-41fc-8d7f-ed195eab9b47", "1A2B-3C4D", "5E3B0C0F8A1D2E4F", strings.Repeat("a", 128)} {
		require.NoError(t, ValidateVolumeIdentity(identity), identity)
	}
	for _, identity := range []string{"", ".", "..", "a/b", "a\x00b", "tab\there", "new\nline", "\x7f", strings.Repeat("a", 129), "bad\xff"} {
		require.Error(t, ValidateVolumeIdentity(identity), "%q", identity)
	}
}
