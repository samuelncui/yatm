package device

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTapeKeyFileHoldsTheValueAfterTheV1Header(t *testing.T) {
	tapes := NewTapes(NewQueue(), nil, TapeScripts{}, t.TempDir())
	for _, test := range []struct{ name, encoded, written string }{
		{"hexadecimal value", "v1:" + strings.Repeat("ab", 32), strings.Repeat("ab", 32)},
		{"non-hexadecimal value", "v1:test", "test"},
		{"empty value", "v1:", ""},
		{"no header", "test", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, recycle, err := tapes.RestoreKey(test.encoded)
			require.NoError(t, err)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, test.written, string(content))
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

			// The callback removes the disposable key directory.
			recycle()
			require.NoDirExists(t, filepath.Dir(path))
		})
	}
}

func TestNewTapeKeyIsAFreshV1KeyWithItsFile(t *testing.T) {
	tapes := NewTapes(NewQueue(), nil, TapeScripts{}, t.TempDir())
	first, path, recycle, err := tapes.NewKey()
	require.NoError(t, err)
	defer recycle()
	require.NoError(t, ValidateTapeKey(first))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.TrimPrefix(first, "v1:"), string(content))

	second, _, recycleSecond, err := tapes.NewKey()
	require.NoError(t, err)
	defer recycleSecond()
	require.NotEqual(t, first, second)
}

func TestTapeKeyValidationRequiresTheV1HexadecimalForm(t *testing.T) {
	valid := "v1:" + strings.Repeat("0f", 32)
	require.NoError(t, ValidateTapeKey(valid))
	key, err := DecodeTapeKey(valid)
	require.NoError(t, err)
	require.Len(t, key, 32)

	for name, encoded := range map[string]string{
		"empty":        "",
		"no header":    strings.Repeat("0f", 32),
		"short":        "v1:" + strings.Repeat("0f", 31),
		"long":         "v1:" + strings.Repeat("0f", 33),
		"non-hex":      "v1:" + strings.Repeat("zz", 32),
		"wrong header": "v2:" + strings.Repeat("0f", 32),
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, ValidateTapeKey(encoded), "64 hexadecimal digits")
			_, err := DecodeTapeKey(encoded)
			require.Error(t, err)
		})
	}
}
