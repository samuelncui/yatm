package executor

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/stretchr/testify/require"

	"github.com/samuelncui/yatm/entity"
)

func writeObservedFile(t *testing.T, name string, content []byte) (string, os.FileInfo) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(filename, content, 0o644))
	info, err := os.Lstat(filename)
	require.NoError(t, err)
	return filename, info
}

func testSignature(hash []byte, size int64) []byte {
	signature, err := entity.NewFileSignature(hash, size)
	if err != nil {
		panic(err)
	}
	return signature
}

func TestContentVerificationReportsTheObservedFileAndRefreshesItsCache(t *testing.T) {
	ctx := context.Background()
	content := []byte("observed content")
	contentHash := sha256.Sum256(content)
	filename, observed := writeObservedFile(t, "file.txt", content)

	// The file is read and hashed, and the result becomes reusable cache state.
	facts, err := new(Executor).VerifyObservedContent(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, int64(len(content)), facts.SizeBytes)
	require.Equal(t, testSignature(contentHash[:], int64(len(content))), facts.Signature)
	require.Equal(t, uint32(observed.Mode()), facts.Mode)
	require.Equal(t, observed.ModTime().UnixNano(), facts.MtimeNs)
	cached, valid, err := signature.ReadCached(filename)
	require.NoError(t, err)
	require.True(t, valid)
	require.Equal(t, testSignature(cached.SHA256[:], facts.SizeBytes), facts.Signature)
}

func TestContentVerificationReadsContentInsteadOfTrustingTheCache(t *testing.T) {
	ctx := context.Background()
	filename, observed := writeObservedFile(t, "file.txt", []byte("saved"))
	_, err := new(Executor).VerifyObservedContent(ctx, filename)
	require.NoError(t, err)

	// Equal metadata with different bytes must still be observed as the bytes on disk.
	require.NoError(t, os.WriteFile(filename, []byte("other"), 0o644))
	require.NoError(t, os.Chtimes(filename, observed.ModTime(), observed.ModTime()))
	require.NoError(t, os.Chmod(filename, observed.Mode()))
	current, err := os.Lstat(filename)
	require.NoError(t, err)
	require.Equal(t, observed.Size(), current.Size())

	otherHash := sha256.Sum256([]byte("other"))
	verified, err := new(Executor).VerifyObservedContent(ctx, filename)
	require.NoError(t, err)
	require.Equal(t, testSignature(otherHash[:], verified.SizeBytes), verified.Signature)
}

func TestContentObservationKeepsRetryableSourceErrors(t *testing.T) {
	ctx := context.Background()
	filename, _ := writeObservedFile(t, "file.txt", []byte("saved"))

	// A source the engine cannot describe stays an error with its original identity, never a silent gap.
	require.NoError(t, os.Remove(filename))
	_, err := new(Executor).VerifyObservedContent(ctx, filename)
	require.ErrorIs(t, err, fs.ErrNotExist)
}
