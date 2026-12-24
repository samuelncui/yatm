package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// compressedDiscItem writes a copy compressed by algorithm, whose decoded content is the path
// repeated, and returns its staged row. damage changes the stored bytes after the recorded
// signature was taken; recorded replaces the recorded stored signature when it is not nil.
func compressedDiscItem(
	t *testing.T, dir string, id int64, path string, algorithm compression.Algorithm, damage func([]byte) []byte, recorded []byte,
) *Item {
	t.Helper()
	plain := []byte(strings.Repeat(path, 20_000))
	var stored bytes.Buffer
	writer := compression.NewStreamWriter(&stored, compression.StreamOptions{Algorithm: algorithm, Workers: 1})
	_, err := writer.Write(plain)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	storedSum := sha256.Sum256(stored.Bytes())
	if recorded == nil {
		recorded = testSignature(storedSum[:], int64(stored.Len()))
	}
	bytesOnDisc := stored.Bytes()
	if damage != nil {
		bytesOnDisc = damage(bytesOnDisc)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, path), bytesOnDisc, 0o644))

	sum := sha256.Sum256(plain)
	return &Item{
		ID: id, Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: int64(len(plain)),
		TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
		Result: &entity.ArchiveCopyResult{
			SizeBytes: int64(len(plain)), Signature: testSignature(sum[:], int64(len(plain))),
			Storage: &entity.StorageMetadata{Compression: string(algorithm), StoredSignature: recorded},
		},
	}
}

// truncated keeps the first half of the stored bytes, so the decoder reaches an unexpected end.
func truncated(stored []byte) []byte { return stored[:len(stored)/2] }

func TestReadBackOfNativeCompressedCopies(t *testing.T) {
	for _, algorithm := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
		t.Run(string(algorithm), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			otherSum := sha256.Sum256([]byte("other stored bytes"))
			runner := newItemTestRunner(t,
				plainDiscItem(t, dir, 1, "a.txt"),
				compressedDiscItem(t, dir, 2, "b.txt", algorithm, nil, nil),
				// The stored signature recorded at the copy differs from the stored bytes.
				compressedDiscItem(t, dir, 3, "c.txt", algorithm, nil, testSignature(otherSum[:], 18)),
				compressedDiscItem(t, dir, 4, "d.txt", algorithm, truncated, nil),
			)
			disc := &discReadBack{dir: dir}

			// A matching copy stays; a stored signature mismatch and a copy that does not decode return.
			_, err := runner.readBackStaged(withJobSettings(ctx), ctx, disc)
			require.ErrorContains(t, err, "did not confirm 2 written files")
			require.NotErrorIs(t, err, mediapkg.ErrReadFailureLimit)
			require.True(t, disc.finalized)
			require.Equal(t, []string{"a.txt", "b.txt"}, stagedPaths(t, runner))
		})
	}
}

// TestTransferReportsADecodeFailureAsEncodedContent pins the error the read-back classifies on: the engine
// delivers it for a real zstd or lz4 decode failure of a native copy.
func TestTransferReportsADecodeFailureAsEncodedContent(t *testing.T) {
	for _, algorithm := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
		t.Run(string(algorithm), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			row := compressedDiscItem(t, dir, 1, "a.txt", algorithm, truncated, nil)
			item := &readBackItem{row: row}
			item.BoundSource = mediapkg.NewBoundSource(
				row.MediaPath, mediapkg.SourceRef{Path: filepath.Join(dir, row.MediaPath)},
				row.Result.GetStorage(), row.Result.GetSizeBytes(), &item.stored,
			)

			var results []transfer.Result
			engine, err := transfer.NewStream(ctx, func(batch []transfer.Result) error {
				results = append(results, batch...)
				return nil
			}, transfer.WithHashPolicy(transfer.HashRead))
			require.NoError(t, err)
			require.NoError(t, engine.Submit(item))
			require.NoError(t, engine.Close())

			require.Len(t, results, 1)
			require.ErrorIs(t, results[0].Err, transfer.ErrEncodedContent)
			require.True(t, mediapkg.IsDecodeFailure(results[0].Err))
			require.False(t, mediapkg.IsReadIOError(results[0].Err))
		})
	}
}

func TestReadBackDecodeFailureOnNativeCopiesNeitherCountsNorResetsTheRun(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	items := []*Item{plainDiscItem(t, dir, 1, "00.txt")}
	sourceErrs := map[string]error{}
	for index := 1; index <= 13; index++ {
		path := fmt.Sprintf("%02d.txt", index)
		if index == 7 {
			items = append(items, compressedDiscItem(t, dir, int64(index+1), path, compression.Zstd, truncated, nil))
			continue
		}
		items = append(items, plainDiscItem(t, dir, int64(index+1), path))
		sourceErrs[path] = fmt.Errorf("lstat failed: %w", syscall.EIO)
	}
	runner := newItemTestRunner(t, items...)
	disc := &discReadBack{dir: dir, sourceErrs: sourceErrs}

	// Six I/O failures, a copy that does not decode and six more are twelve in a row.
	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, disc)
	require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	require.Equal(t, []string{"00.txt"}, stagedPaths(t, runner))
}
