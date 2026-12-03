package media

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPathNamerNumbersTakenNamesAndReusesDirectories(t *testing.T) {
	existing := map[string]PathEntry{
		"docs":           {Exists: true, Directory: true},
		"docs/a.txt":     {Exists: true},
		"flat":           {Exists: true},
		"b.txt.yatm.zst": {Exists: true},
	}
	namer := &PathNamer{Existing: func(path string) (PathEntry, error) { return existing[path], nil }}
	for _, tc := range []struct{ relative, suffix, want string }{
		{"docs/a.txt", "", "docs/a.1.txt"},
		{"docs/a.txt", "", "docs/a.2.txt"},
		{"docs/new.txt", "", "docs/new.txt"},
		{"flat/x", "", "flat.1/x"},
		{"flat/y", "", "flat.1/y"},
		{"b.txt", ".yatm.zst", "b.txt.yatm.1.zst"},
		{"c", "", "c"},
	} {
		got, err := namer.Resolve(tc.relative, tc.suffix)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

func TestPathNamerKeepsOnlyChangedNamesAndDirectories(t *testing.T) {
	// A file written under its requested name is looked up through the other files of the write, not
	// remembered; a directory and a renamed file are remembered.
	planned := map[string]bool{"b.txt.yatm.zst": true, "plain": true, "a.1.txt": true}
	namer := &PathNamer{Existing: func(path string) (PathEntry, error) { return PathEntry{Exists: path == "a.txt"}, nil }, Planned: func(path, _ string) (bool, error) { return planned[path], nil }}
	for _, tc := range []struct{ relative, suffix, want string }{
		{"plain", "", "plain"},
		{"a.txt", "", "a.2.txt"},
		{"dir/file", "", "dir/file"},
		{"b.txt", ".yatm.zst", "b.txt.yatm.1.zst"},
		{"dir", "", "dir.1"},
	} {
		got, err := namer.Resolve(tc.relative, tc.suffix)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	require.Equal(t, map[string]bool{"dir": true, "b.txt.yatm.1.zst": false, "a.2.txt": false, "dir.1": false}, namer.chosen)
}
