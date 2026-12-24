package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// compressedCopyItem encodes one source into frames of its algorithm, as an Archive copy does.
type compressedCopyItem struct {
	*transfer.SimpleJob
	algorithm compression.Algorithm
}

func (i *compressedCopyItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return string(i.algorithm), func(dst io.Writer) (io.WriteCloser, error) {
		return compression.NewStreamWriter(dst, compression.StreamOptions{Algorithm: i.algorithm, Workers: 2}), nil
	}
}

// writeCompressedCopy runs a real transfer copy whose encoder is the compression package, so the file
// carries the managed signature entry the Archive writer leaves. It returns the stored size.
func writeCompressedCopy(t *testing.T, target string, plain []byte, algorithm compression.Algorithm) int64 {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, plain, 0o644))
	item := &compressedCopyItem{SimpleJob: &transfer.SimpleJob{Path: source, Dsts: []string{target}}, algorithm: algorithm}
	var failure error
	stream, err := transfer.NewStream(t.Context(), func(results []transfer.Result) error {
		for _, result := range results {
			failure = errors.Join(failure, result.Err)
			for _, written := range result.Targets {
				failure = errors.Join(failure, written.Err)
			}
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashReadRefresh))
	require.NoError(t, err)
	require.NoError(t, stream.Submit(item))
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Wait())
	require.NoError(t, failure)
	info, err := os.Stat(target)
	require.NoError(t, err)
	require.Less(t, info.Size(), int64(len(plain)), "fixture must actually shrink")
	return info.Size()
}

func compressedFixturePlain() []byte { return bytes.Repeat([]byte("yatm compressed copy "), 4096) }

func TestInspectCopyDecodesOnlyMarkedCompressedCopies(t *testing.T) {
	// A file is a compressed copy by its readable signature entry alone, whatever its name: a renamed
	// or numbered copy is recognized and an original named like a copy is not. Every other file, one
	// with a malformed entry included, is taken as is.
	root := t.TempDir()
	plain := compressedFixturePlain()
	original := []byte("an original named like a copy")
	zst, lz := compression.Suffix(compression.Zstd), compression.Suffix(compression.LZ4)

	// Valid entries for both algorithms, with the algorithm each entry names.
	stored := map[string]int64{
		"a.txt" + zst: writeCompressedCopy(t, filepath.Join(root, "a.txt"+zst), plain, compression.Zstd),
		"b.txt" + lz:  writeCompressedCopy(t, filepath.Join(root, "b.txt"+lz), plain, compression.LZ4),
	}
	algorithms := map[string]compression.Algorithm{"a.txt" + zst: compression.Zstd, "b.txt" + lz: compression.LZ4}

	// A copy renamed by a user, numbered after a name collision, or named like neither suffix is still
	// recognized, and its entry decides its algorithm even where the name says another.
	for name, algorithm := range map[string]compression.Algorithm{
		"renamed.bin": compression.Zstd, "x.yatm.1.zst": compression.Zstd, "y.yatm.2.lz4": compression.LZ4, "other.bin" + zst: compression.LZ4,
	} {
		stored[name] = writeCompressedCopy(t, filepath.Join(root, name), plain, algorithm)
		algorithms[name] = algorithm
	}

	// A stale entry: the mtime changed but the size still matches, so it is still compressed.
	stale := filepath.Join(root, "stale.txt"+zst)
	stored["stale.txt"+zst] = writeCompressedCopy(t, stale, plain, compression.Zstd)
	algorithms["stale.txt"+zst] = compression.Zstd
	earlier := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(stale, earlier, earlier))

	// No entry: the bytes are valid frames, but nothing marks them.
	frames := new(bytes.Buffer)
	writer := compression.NewStreamWriter(frames, compression.StreamOptions{Algorithm: compression.Zstd, Workers: 1})
	_, err := writer.Write(plain)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, os.WriteFile(filepath.Join(root, "missing.bin"+zst), frames.Bytes(), 0o644))

	// A plain file named like a copy, with no entry, and an ordinary file without the suffix.
	require.NoError(t, os.WriteFile(filepath.Join(root, "orig"+zst), original, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "plain.txt"), original, 0o644))

	// A replaced file: the entry's stored size no longer equals the file, so it is stored as is.
	replaced := filepath.Join(root, "replaced.txt"+lz)
	writeCompressedCopy(t, replaced, plain, compression.LZ4)
	require.NoError(t, os.WriteFile(replaced, append(original, 'x'), 0o644))

	// A malformed entry: the marker cannot be read, so the compressed bytes are taken as is.
	malformed := filepath.Join(root, "malformed.txt"+zst)
	writeCompressedCopy(t, malformed, plain, compression.Zstd)
	name := "acp.signature"
	if runtime.GOOS != "darwin" {
		name = "user." + name
	}
	if err := unix.Setxattr(malformed, name, []byte("not a signature entry"), 0); err != nil {
		t.Skipf("fixture filesystem does not support signature entries: %v", err)
	}
	_, _, err = signature.Read(malformed)
	require.Error(t, err, "the fixture's entry is malformed")

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 12)
	for _, child := range entries {
		name := child.Name()
		info, err := child.Info()
		require.NoError(t, err)
		entry := &InventoryEntry{Path: name, Info: info}
		InspectCopy(filepath.Join(root, name), entry)
		observed := entry.Info
		// The one read of the entry stays on the inventory entry, as signature.Read returns it.
		wantEntry, wantStatus, wantErr := signature.Read(filepath.Join(root, name))
		require.Equal(t, SignatureRead{Entry: wantEntry, Status: wantStatus, Err: wantErr}, entry.Signature, name)
		require.Equal(t, info.ModTime(), observed.ModTime(), name)
		require.Equal(t, info.Mode(), observed.Mode(), name)
		want, compressed := stored[name]
		if !compressed {
			// Every other file is stored as is, with its own size, no algorithm and no stored size.
			require.Equal(t, info.Size(), observed.Size(), name)
			require.Nil(t, entry.Storage, name)
			require.Nil(t, entry.StoredSize, name)
			continue
		}
		// Marked copies report the plaintext size, the algorithm their entry names and their own bytes
		// as the stored size.
		require.Equal(t, int64(len(plain)), observed.Size(), name)
		require.Equal(t, string(algorithms[name]), entry.Storage.GetMetadata().GetCompression(), name)
		require.NotNil(t, entry.StoredSize, name)
		require.Equal(t, want, *entry.StoredSize, name)
		require.Equal(t, info.Size(), want, name)
	}
}

func TestFileStreamSharesTheWriteWorkersAmongConcurrentFiles(t *testing.T) {
	// A write's workers are split among the files written at once, at least one each, so the write's
	// compression stays bounded by its workers; a write of one file at a time keeps them all.
	choice := &Compression{Stream: compression.StreamOptions{Algorithm: compression.LZ4, Level: compression.LevelBest, Workers: 32}}
	require.Equal(t, 8, AccessConcurrentRandom.Concurrency())
	require.Equal(t, 1, AccessRandom.Concurrency())
	require.Equal(t, 1, AccessSequential.Concurrency())
	for concurrency, workers := range map[int]int{8: 4, 1: 32, 0: 32, 64: 1} {
		stream := choice.FileStream(concurrency)
		require.Equal(t, workers, stream.Workers, "concurrency %d", concurrency)
		require.Equal(t, compression.LZ4, stream.Algorithm)
		require.Equal(t, compression.LevelBest, stream.Level)
	}
	require.Equal(t, 32, choice.Stream.Workers, "the write's own choice is unchanged")
	choice.Stream.Workers = 4
	require.Equal(t, 1, choice.FileStream(AccessConcurrentRandom.Concurrency()).Workers)
}

func TestCopyDecoderHashesTheStoredBytes(t *testing.T) {
	plain := compressedFixturePlain()
	var stored bytes.Buffer
	writer := compression.NewStreamWriter(&stored, compression.StreamOptions{Algorithm: compression.Zstd, Workers: 2})
	_, err := writer.Write(plain)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	metadata := &entity.StorageMetadata{Compression: "zstd"}
	sum := sha256.Sum256(stored.Bytes())
	want, err := entity.NewFileSignature(sum[:], int64(stored.Len()))
	require.NoError(t, err)

	// A decode that reaches the end hashes every stored byte, and a run that starts over discards the last.
	var hash StoredHash
	require.Nil(t, hash.Signature())
	_, decode, size := copyDecoder(metadata, int64(len(plain)), &hash)
	require.Equal(t, int64(len(plain)), size)
	for range 2 {
		reader, err := decode(bytes.NewReader(stored.Bytes()))
		require.NoError(t, err)
		decoded, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, plain, decoded)
		require.Equal(t, want, hash.Signature())
	}

	// A decode that stops early or fails has hashed no complete copy.
	reader, err := decode(bytes.NewReader(stored.Bytes()))
	require.NoError(t, err)
	_, err = io.ReadFull(reader, make([]byte, 16))
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.Nil(t, hash.Signature())
	damaged := bytes.Clone(stored.Bytes())
	damaged[len(damaged)/2] ^= 0xff
	reader, err = decode(bytes.NewReader(damaged))
	require.NoError(t, err)
	_, err = io.ReadAll(reader)
	require.Error(t, err)
	require.NoError(t, reader.Close())
	require.Nil(t, hash.Signature())

	// Without a hash the decoder is the plain one.
	_, decode, _ = copyDecoder(metadata, int64(len(plain)), nil)
	reader, err = decode(bytes.NewReader(stored.Bytes()))
	require.NoError(t, err)
	decoded, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, plain, decoded)
}

// algorithmNamed returns the algorithm a test fixture's name ends with; fixtures are named by it,
// while the product decides from a copy's signature entry alone.
func algorithmNamed(name string) compression.Algorithm {
	if strings.HasSuffix(name, compression.Suffix(compression.LZ4)) {
		return compression.LZ4
	}
	return compression.Zstd
}

// A compressed copy marked by ACP v0.3.0 is still recognized by its signature entry.
func TestInspectCopyRecognizesACopyMarkedByAnEarlierRelease(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "fileio", "signature", "testdata", "earlier_entries.json"))
	require.NoError(t, err)
	var fixtures []struct {
		Name    string `json:"name"`
		Content string `json:"content"`
		MtimeNS int64  `json:"mtime_ns"`
		Xattr   string `json:"xattr"`
	}
	require.NoError(t, json.Unmarshal(data, &fixtures))
	attribute := "user.acp.signature"
	if runtime.GOOS == "darwin" {
		attribute = "acp.signature"
	}

	for _, fixture := range fixtures {
		// Only the encoded entry marks a copy; the file's name does not.
		filename := filepath.Join(t.TempDir(), fixture.Name)
		require.NoError(t, os.WriteFile(filename, []byte(fixture.Content), 0o644))
		at := time.Unix(0, fixture.MtimeNS)
		require.NoError(t, os.Chtimes(filename, at, at))
		value, err := hex.DecodeString(fixture.Xattr)
		require.NoError(t, err)
		require.NoError(t, unix.Setxattr(filename, attribute, value, 0))
		info, err := os.Lstat(filename)
		require.NoError(t, err)

		entry := &InventoryEntry{Path: fixture.Name, Info: info}
		InspectCopy(filename, entry)
		require.NoError(t, entry.Signature.Err)
		require.Equal(t, signature.Fresh, entry.Signature.Status, fixture.Name)
		if fixture.Name != "encoded" {
			require.Nil(t, entry.StoredSize, fixture.Name)
			continue
		}
		require.Equal(t, "zstd", entry.Storage.Metadata.GetCompression())
		require.EqualValues(t, len(fixture.Content), *entry.StoredSize)
		require.EqualValues(t, 31, entry.Info.Size())
	}
}
