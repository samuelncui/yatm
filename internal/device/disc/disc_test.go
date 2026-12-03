package disc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateLabel(t *testing.T) {
	// A label is at most 32 bytes, counted in bytes, and holds no control character.
	for _, name := range []string{"", "D000042", "Family Photos (2024)", "2024-03-04-05-06-07-08", strings.Repeat("a", 32), "照片", strings.Repeat("照", 10)} {
		require.NoError(t, ValidateLabel(name), name)
	}
	for _, name := range []string{strings.Repeat("a", 33), strings.Repeat("照", 11), "a\nb", "a\x00b", "tab\there", "\x7f", "a\u0085b"} {
		require.Error(t, ValidateLabel(name), name)
	}
}
