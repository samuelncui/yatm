package media

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func testCompression(algorithm compression.Algorithm) *Compression {
	return &Compression{Rule: compression.NewRule(algorithm, true, compression.BuiltinExclusions(), nil),
		Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2}}
}

// encodedCopyItem copies one source to its Media target with the target's encoder, as an Archive
// copy item does.
type encodedCopyItem struct {
	*transfer.SimpleJob
	target TargetRef
}

func (i *encodedCopyItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return i.target.Encoder()
}

// copyToTargets runs one real transfer copy of each source to its target and returns the stored sizes
// the engine reports by target path.
func copyToTargets(t *testing.T, sources map[string][]byte, targets map[string]TargetRef) map[string]int64 {
	t.Helper()
	root := t.TempDir()
	stored := make(map[string]int64)
	var failure error
	stream, err := transfer.NewStream(t.Context(), func(results []transfer.Result) error {
		for _, result := range results {
			failure = errors.Join(failure, result.Err)
			for _, written := range result.Targets {
				failure = errors.Join(failure, written.Err)
				stored[written.Path] = written.StoredSize
			}
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashReadRefresh))
	require.NoError(t, err)
	for name, content := range sources {
		source := filepath.Join(root, strings.ReplaceAll(name, "/", "_"))
		require.NoError(t, os.WriteFile(source, content, 0o644))
		target := targets[name]
		require.NoError(t, stream.Submit(&encodedCopyItem{SimpleJob: &transfer.SimpleJob{Path: source, Dsts: []string{target.Path}}, target: target}))
	}
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Wait())
	require.NoError(t, failure)
	return stored
}

// requireCompressedCopy checks that filename is a marked compressed copy of plain occupying stored bytes.
func requireCompressedCopy(t *testing.T, filename string, plain []byte, stored int64) {
	t.Helper()
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, stored, info.Size())
	require.Less(t, stored, int64(len(plain)), "compressible content occupies less than its size")
	entry := &InventoryEntry{Info: info}
	InspectCopy(filename, entry)
	require.Equal(t, int64(len(plain)), entry.Info.Size())
	require.Equal(t, &stored, entry.StoredSize)
	require.Equal(t, string(algorithmNamed(filename)), entry.Storage.GetMetadata().GetCompression())
	file, err := os.Open(filename)
	require.NoError(t, err)
	defer file.Close()
	decoded, err := io.ReadAll(compression.NewStreamReader(file))
	require.NoError(t, err)
	require.Equal(t, plain, decoded)
}

// fillCompressedInventory writes a marked compressed copy and a file as is below root, and returns the
// copy's plaintext and the bytes it occupies.
func fillCompressedInventory(t *testing.T, root string) (plain []byte, stored int64) {
	t.Helper()
	plain = bytes.Repeat([]byte("inventoried compressed copy "), 4096)
	target := TargetRef{Path: filepath.Join(root, "notes.txt.yatm.zst"),
		Encoding: &Encoding{Stream: compression.StreamOptions{Algorithm: compression.Zstd, Workers: 2}}}
	stored = copyToTargets(t, map[string][]byte{"notes.txt": plain}, map[string]TargetRef{"notes.txt": target})[target.Path]
	require.NoError(t, os.WriteFile(filepath.Join(root, "plain.txt"), []byte("as is"), 0o644))
	return plain, stored
}

// requireCompressedInventory checks that the Session's inventory reports the compressed copy's plaintext
// size and stored size, and the other file as is: the walk every mounted filesystem shares.
func requireCompressedInventory(t *testing.T, session ReadSession, plain []byte, stored int64) {
	t.Helper()
	entries := make(map[string]*InventoryEntry)
	require.NoError(t, session.WalkInventory(t.Context(), nil, func(entry *InventoryEntry) error {
		entries[entry.Path] = entry
		return nil
	}))
	require.Len(t, entries, 2)
	require.Equal(t, int64(len(plain)), entries["notes.txt.yatm.zst"].Info.Size())
	require.Equal(t, &stored, entries["notes.txt.yatm.zst"].StoredSize)
	require.Equal(t, int64(5), entries["plain.txt"].Info.Size())
	require.Nil(t, entries["plain.txt"].StoredSize)
}

func TestVolumeWriteSessionStoresCompressedCopies(t *testing.T) {
	// A compressible file becomes a suffixed compressed copy; an excluded extension and a file under
	// the minimum are written as is.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	plain := bytes.Repeat([]byte("volume compressed copy "), 4096)
	small := []byte("as is")
	sources := map[string][]byte{"docs/notes.txt": plain, "photo.jpg": plain, "small.txt": small}
	bound := int64(compression.StreamOptions{Algorithm: compression.Zstd}.Bound(uint64(len(plain))))
	require.Greater(t, bound, int64(len(plain)))

	// The allowance holds exactly the compressed copy's bound and the plain files' sizes.
	session := &volumeWriteSession{FileWriter: FileWriter{Compression: testCompression(compression.Zstd)}, disk: &volumeDisk{root: root},
		available: bound + int64(len(plain)+len(small))}
	targets := make(map[string]TargetRef)
	for _, name := range []string{"docs/notes.txt", "photo.jpg", "small.txt"} {
		target, err := session.Target(name, int64(len(sources[name])))
		require.NoError(t, err, name)
		targets[name] = target
	}
	require.Equal(t, filepath.Join(root, "docs", "notes.txt.yatm.zst"), targets["docs/notes.txt"].Path)
	require.Equal(t, ".yatm.zst", targets["docs/notes.txt"].Suffix())
	require.Equal(t, filepath.Join(root, "photo.jpg"), targets["photo.jpg"].Path)
	require.Equal(t, filepath.Join(root, "small.txt"), targets["small.txt"].Path)
	require.Nil(t, targets["photo.jpg"].Encoding)
	require.Nil(t, targets["small.txt"].Encoding)
	// The Volume writes eight files at once, so each copy gets a share of the write's two workers.
	require.Equal(t, 1, targets["docs/notes.txt"].Encoding.Stream.Workers)

	// A further compressible file does not fit before the first copy returns its unused bound.
	more := plain[:len(plain)/2]
	_, err = session.Target("more.txt", int64(len(more)))
	require.ErrorIs(t, err, ErrCapacityBoundary)

	// Real transfer copies through the encoder; the compressed copy carries its marking signature entry.
	written := copyToTargets(t, sources, targets)
	stored := written[targets["docs/notes.txt"].Path]
	requireCompressedCopy(t, targets["docs/notes.txt"].Path, plain, stored)
	for _, name := range []string{"photo.jpg", "small.txt"} {
		content, err := os.ReadFile(targets[name].Path)
		require.NoError(t, err)
		require.Equal(t, sources[name], content, name)
		require.Equal(t, int64(len(content)), written[targets[name].Path], name)
	}

	// The closed encoder returned the unused bound, so the reservation now holds the bytes written.
	require.Equal(t, stored+int64(len(plain)+len(small)), session.planned.Load())
	target, err := session.Target("more.txt", int64(len(more)))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "more.txt.yatm.zst"), target.Path)

	// Without compression every file reserves and is written as its plaintext.
	plainSession := &volumeWriteSession{disk: &volumeDisk{root: root}, available: int64(len(plain))}
	target, err = plainSession.Target("notes.txt", int64(len(plain)))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "notes.txt"), target.Path)
	require.Nil(t, target.Encoding)
}

func TestVolumeSessionsRejectSymlinkPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "source.txt"), []byte("source"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "linked")))

	read := &volumeReadSession{MountedFiles: MountedFiles{Root: root}}
	_, err = read.Source(ReadRequest{Path: "linked/source.txt"})
	require.ErrorContains(t, err, "contains a symlink")

	write := &volumeWriteSession{disk: &volumeDisk{root: root}, available: 1 << 20}
	_, err = write.Target("linked/target.txt", 6)
	require.ErrorContains(t, err, "contains a symlink")
}
