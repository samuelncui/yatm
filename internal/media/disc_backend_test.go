package media

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestNewDiscNamePrefersTheGivenNameThenDiscInfosSuggestionThenTheUUID(t *testing.T) {
	// disc_info's suggested name wins over the burn UUID.
	require.Equal(t, "PHOTOS 2024", newDiscName("", &device.Identification{Name: "PHOTOS 2024"}, "uuid-1"))
	// A given name wins over the suggestion.
	require.Equal(t, "Chosen", newDiscName("Chosen", &device.Identification{Name: "PHOTOS 2024"}, "uuid-1"))
	// No suggestion and no given name falls back to the UUID.
	require.Equal(t, "uuid-1", newDiscName("", &device.Identification{}, "uuid-1"))
	// A suggestion too long for a volume label is no suggestion.
	require.Equal(t, "uuid-1", newDiscName("", &device.Identification{Name: strings.Repeat("a", 33)}, "uuid-1"))
}

func newTestDiscWriteSession(t *testing.T, discAvailable, stagingAvailable int64) *discWriteSession {
	t.Helper()
	staging, err := resource.NewTemporaryDirectory(t.TempDir(), "disc-burn-")
	require.NoError(t, err)
	return &discWriteSession{
		logger: logrus.New(), FileWriter: FileWriter{sessionInfo: sessionInfo{Descriptor: &Descriptor{}}}, staging: staging, files: staging.Directory,
		discAvailable: discAvailable, stagingAvailable: stagingAvailable, directories: map[string]struct{}{}, copies: map[string]string{},
	}
}

// zstdCompression compresses every file of at least the minimum size.
func zstdCompression() *Compression {
	return &Compression{
		Rule:   compression.NewRule(compression.Zstd, true, nil, nil),
		Stream: compression.StreamOptions{Algorithm: compression.Zstd, Workers: 1},
	}
}

func TestDiscWriteTargetPlansWholeBlocksAndDirectories(t *testing.T) {
	s := newTestDiscWriteSession(t, 1<<40, 1<<40)

	// A file takes its data blocks and one record block; each new directory takes three blocks.
	target, err := s.Target("a/b/c.txt", 1)
	require.NoError(t, err)
	require.True(t, target.Listed, "a copy stored as is is read from its original")
	require.Equal(t, "a/b/c.txt", target.MediaPath)
	require.EqualValues(t, 2048+2048+2*3*2048, s.discPlanned)
	require.Zero(t, s.stagingPlanned, "a listed copy takes no staging space")
	_, err = s.Target("a/b/d.txt", 3000)
	require.NoError(t, err)
	require.EqualValues(t, 16384+4096+2048, s.discPlanned)

	// A file larger than one 4 GiB extent takes a record per extent.
	planned := s.discPlanned
	_, err = s.Target("big.bin", 5<<30)
	require.NoError(t, err)
	require.EqualValues(t, planned+5<<30+2*2048, s.discPlanned)
}

func TestDiscWriteTargetStopsAtEitherCapacity(t *testing.T) {
	// The disc runs out first: the refused file reserves nothing.
	s := newTestDiscWriteSession(t, 3*2048, 1<<40)
	_, err := s.Target("one.txt", 2048)
	require.NoError(t, err)
	_, err = s.Target("two.txt", 1)
	require.ErrorIs(t, err, ErrCapacityBoundary)
	require.EqualValues(t, 2*2048, s.discPlanned)

	// The staging filesystem runs out first, which only a compressed copy uses.
	s = newTestDiscWriteSession(t, 1<<40, 3*4096)
	s.Compression = zstdCompression()
	_, err = s.Target("one.txt", 4096)
	require.NoError(t, err)
	_, err = s.Target("two.txt", 4096)
	require.ErrorIs(t, err, ErrCapacityBoundary)
	_, err = s.Target("tiny.txt", 1)
	require.NoError(t, err, "a file stored as is needs no staging space")
}

func TestDiscWriteCompressedCopyIsStagedAndReturnsUnusedReservation(t *testing.T) {
	s := newTestDiscWriteSession(t, 1<<40, 1<<40)
	s.Caps = Capabilities{}
	s.Compression = zstdCompression()
	s.Namer.Planned = func(string, string) (bool, error) { return false, nil }
	target, err := s.Target("dir/notes.txt", 1<<20)
	require.NoError(t, err)
	require.False(t, target.Listed)
	require.Equal(t, "dir/notes.txt.yatm.zst", target.MediaPath)
	require.True(t, strings.HasSuffix(target.Path, filepath.Join(filepath.Base(s.staging.Directory), "dir", "notes.txt.yatm.zst")), target.Path)
	require.Equal(t, "zstd", string(target.Encoding.Stream.Algorithm))
	reserved := s.discPlanned
	require.Greater(t, reserved, int64(1<<20), "the codec's bound exceeds the plaintext")

	// The encoder returns what the copy did not use once it closes, and the burn reads the staged file.
	target.Encoding.Settle(3000)
	require.EqualValues(t, discDataCost(3000)+3*discBlock, s.discPlanned)
	target.Copied("/ignored")
	require.Equal(t, map[string]string{"dir/notes.txt.yatm.zst": target.Path}, s.copies)

	// A file below the minimum is listed from its original under its own name.
	small, err := s.Target("dir/small.txt", 10)
	require.NoError(t, err)
	small.Copied("/source/small.txt")
	require.Equal(t, "/source/small.txt", s.copies["dir/small.txt"])

	// A second file named like the first copy takes the next numbered name.
	taken, err := s.Target("dir/notes.txt.yatm.zst", 10)
	require.NoError(t, err)
	require.Equal(t, "dir/notes.txt.yatm.1.zst", taken.MediaPath)
}

func TestDiscWriteFinalizeBurnsOnlyAcceptedCopiesAfterNormalEnd(t *testing.T) {
	// A stop other than a capacity boundary burns nothing and removes the staging directory.
	s := newTestDiscWriteSession(t, 1<<40, 1<<40)
	target, err := s.Target("one.txt", 1)
	require.NoError(t, err)
	target.Copied("/source/one.txt")
	result, err := s.Finalize(context.Background(), context.Canceled)
	require.Nil(t, result)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.NoDirExists(t, s.staging.Directory)

	// Any other stop prevents the burn also when a file that does not fit already reported the full disc.
	for _, stop := range []error{context.Canceled, syscall.EIO, errors.New("record result failed")} {
		s = newTestDiscWriteSession(t, 1<<40, 1<<40)
		target, err = s.Target("one.txt", 1)
		require.NoError(t, err)
		target.Copied("/source/one.txt")
		result, err = s.Finalize(context.Background(), errors.Join(fmt.Errorf("copy failed, %w", stop), ErrTargetNoSpace))
		require.Nil(t, result, "%v", stop)
		require.ErrorIs(t, err, ErrFinalizeUnusable)
		require.NoDirExists(t, s.staging.Directory)
	}

	// Nothing accepted: no burn runs and no file is published, so no Disc is created.
	s = newTestDiscWriteSession(t, 1<<40, 1<<40)
	directory := s.staging.Directory
	result, err = s.Finalize(context.Background(), ErrCapacityBoundary)
	require.NoError(t, err)
	require.Same(t, s.Descriptor, result.Media)
	require.NoDirExists(t, directory)
}

func TestDiscInventoryReportsCompressedCopies(t *testing.T) {
	// The Disc's read Session walks like a Volume's, reporting a marked compressed copy's plaintext size
	// and stored size.
	root := t.TempDir()
	plain, stored := fillCompressedInventory(t, root)
	requireCompressedInventory(t, &discReadSession{MountedFiles: MountedFiles{Root: root}}, plain, stored)
}
