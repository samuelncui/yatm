package media

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

func TestMountedFilesListsOrdinaryFilesAndResolvesSources(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a", "b", "c.txt"), []byte("c"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "top.txt"), []byte("top"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(root, "top.txt"), filepath.Join(root, "link")))

	files := MountedFiles{Root: root}
	listed := map[string]int64{}
	require.NoError(t, files.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
		listed[entry.Path] = entry.Info.Size()
		return nil
	}))
	require.Equal(t, map[string]int64{"a/b/c.txt": 1, "top.txt": 3}, listed)

	source, err := files.Source(ReadRequest{Path: "a/b/c.txt"})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "a", "b", "c.txt"), source.Path)
	_, err = files.Source(ReadRequest{Path: "link"})
	require.Error(t, err)
}

func TestMountedFilesReportsAnUnreadableDirectoryAndContinues(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	locked := filepath.Join(root, "a-locked")
	require.NoError(t, os.MkdirAll(locked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "hidden.txt"), []byte("h"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "z.txt"), []byte("z"), 0o644))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if opened, err := os.Open(locked); err == nil {
		require.NoError(t, opened.Close())
		t.Skip("current user can open directories without permission bits")
	}

	// The walk reports the directory it could not open and lists the files after it.
	files := MountedFiles{Root: root}
	var listed, failed []string
	require.NoError(t, files.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
		if entry.Err != nil {
			require.ErrorIs(t, entry.Err, os.ErrPermission)
			failed = append(failed, entry.Path)
			return nil
		}
		listed = append(listed, entry.Path)
		return nil
	}))
	require.Equal(t, []string{"a-locked"}, failed)
	require.Equal(t, []string{"z.txt"}, listed)

	// The callback stops the walk by returning an error.
	require.ErrorIs(t, files.WalkInventory(t.Context(), nil, func(*InventoryEntry) error { return os.ErrDeadlineExceeded }), os.ErrDeadlineExceeded)
}

func TestFileWriterAdmitsFilesAndReservesCompressedBounds(t *testing.T) {
	writer := &FileWriter{Compression: &Compression{
		Rule:   compression.NewRule(compression.Zstd, true, compression.BuiltinExclusions(), nil),
		Stream: compression.StreamOptions{Algorithm: compression.Zstd, Workers: 2},
	}}

	admitted, err := writer.Admit("docs/a.txt", 4096)
	require.NoError(t, err)
	require.Equal(t, compression.Suffix(compression.Zstd), admitted.Suffix)
	require.Equal(t, int64(compression.StreamOptions{Algorithm: compression.Zstd}.Bound(4096)), admitted.Reserved)
	name, err := writer.Name(admitted)
	require.NoError(t, err)
	require.Equal(t, "docs/a.txt"+admitted.Suffix, name)

	settled := int64(-1)
	encoding := writer.Encoding(admitted, func(stored int64) { settled = stored })
	require.True(t, writer.Reserved.Open())
	encoding.Settle(7)
	require.Equal(t, int64(7), settled)
	require.False(t, writer.Reserved.Open())

	// A file stored as is reserves its size and carries no encoding.
	plain := &FileWriter{}
	admitted, err = plain.Admit("a.txt", 10)
	require.NoError(t, err)
	require.Equal(t, FileAdmission{Relative: "a.txt", Reserved: 10}, admitted)
	require.Nil(t, plain.Encoding(admitted, func(int64) {}))
	require.Nil(t, plain.UntrackedEncoding(admitted))

	_, err = plain.Admit("a.txt", -1)
	require.ErrorContains(t, err, "negative")
	_, err = plain.Admit("../a.txt", 1)
	require.Error(t, err)
}

func TestWritableBytesLeavesTheReserve(t *testing.T) {
	const gib = int64(1) << 30
	// Up to 100 GiB the reserve is the 1 GiB floor; above it the reserve is 1% of the total.
	require.Equal(t, 9*gib, writableBytes(10*gib, 50*gib))
	require.Equal(t, 99*gib, writableBytes(100*gib, 100*gib))
	require.Equal(t, gib, writableBytes(5*gib, 400*gib))
	require.Equal(t, 198*gib, writableBytes(200*gib, 200*gib))
	// The reserve is never negative space: free bytes below it leave nothing to write.
	require.Zero(t, writableBytes(gib/2, 50*gib))
	require.Zero(t, writableBytes(2*gib, 400*gib))

	total, writable, err := writableCapacity(t.TempDir())
	require.NoError(t, err)
	require.Positive(t, total)
	require.GreaterOrEqual(t, writable, int64(0))
}
