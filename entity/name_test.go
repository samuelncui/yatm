package entity

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestNumberedName(t *testing.T) {
	for _, tc := range []struct {
		name   string
		number int
		want   string
	}{
		{"name.ext", 0, "name.ext"},
		{"name.ext", 1, "name.1.ext"},
		{"name.ext", 12, "name.12.ext"},
		{"a.tar.gz", 1, "a.tar.1.gz"},
		{"name", 2, "name.2"},
		{".bashrc", 1, ".bashrc.1"},
		{".a.b", 1, ".a.1.b"},
		{"name.", 1, "name.1."},
		{"name.ext.yatm.zst", 1, "name.ext.yatm.1.zst"},
		{"照片.jpg", 3, "照片.3.jpg"},
	} {
		require.Equal(t, tc.want, NumberedName(tc.name, tc.number), "%s %d", tc.name, tc.number)
	}
}

func TestNumberedNameStaysWithinLimit(t *testing.T) {
	for _, name := range []string{
		strings.Repeat("n", MaxNameBytes),
		strings.Repeat("n", MaxNameBytes-4) + ".txt",
		strings.Repeat("é", MaxNameBytes/2) + "x",
		strings.Repeat("é", 60) + "." + strings.Repeat("é", 66),
		"." + strings.Repeat("é", 127),
		"a." + strings.Repeat("x", MaxNameBytes-2),
	} {
		for _, number := range []int{1, 9, 10, 1000} {
			got := NumberedName(name, number)
			require.LessOrEqual(t, len(got), MaxNameBytes, "%q %d", name, number)
			require.True(t, utf8.ValidString(got), "%q %d", name, number)
			require.NoError(t, ValidatePathComponent(got))
		}
	}
	require.Equal(t, strings.Repeat("n", MaxNameBytes-4)+".txt", NumberedName(strings.Repeat("n", MaxNameBytes-4)+".txt", 0))
	require.Equal(t, strings.Repeat("n", MaxNameBytes-4)+".txt", NumberedName(strings.Repeat("n", MaxNameBytes)+".txt", 0))
	require.Equal(t, strings.Repeat("n", MaxNameBytes-6)+".1.txt", NumberedName(strings.Repeat("n", MaxNameBytes-4)+".txt", 1))
	require.Equal(t, strings.Repeat("é", 126)+".1", NumberedName(strings.Repeat("é", 127)+"x", 1))
}

func TestResolveName(t *testing.T) {
	used := map[string]bool{"a.tar.gz": true, "a.tar.1.gz": true, ".rc": true}
	taken := func(candidate string) (bool, error) { return used[candidate], nil }
	got, err := ResolveName("a.tar.gz", taken)
	require.NoError(t, err)
	require.Equal(t, "a.tar.2.gz", got)
	got, err = ResolveName(".rc", taken)
	require.NoError(t, err)
	require.Equal(t, ".rc.1", got)
	got, err = ResolveName("free", taken)
	require.NoError(t, err)
	require.Equal(t, "free", got)

	_, err = ResolveName("x", func(string) (bool, error) { return false, errors.New("stop") })
	require.EqualError(t, err, "stop")
}

func TestResolveNameFromSkipsKnownNumbers(t *testing.T) {
	var probed []string
	got, number, err := ResolveNameFrom("a.txt", 2, func(candidate string) (bool, error) {
		probed = append(probed, candidate)
		return candidate == "a.2.txt", nil
	})
	require.NoError(t, err)
	require.Equal(t, "a.3.txt", got)
	require.Equal(t, 3, number)
	require.Equal(t, []string{"a.2.txt", "a.3.txt"}, probed)
}
