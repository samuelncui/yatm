package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// compressedSession stores the files its rule suffixes as compressed copies on a real LTFS or Volume
// write Session, naming and encoding them as a write with compression does.
type compressedSession struct {
	mediapkg.WriteSession
	compression *mediapkg.Compression
}

func (s *compressedSession) Target(relative string, size int64) (mediapkg.TargetRef, error) {
	suffix := s.compression.Suffix(relative, size)
	target, err := s.WriteSession.Target(relative+suffix, size)
	if suffix != "" {
		target.Encoding = &mediapkg.Encoding{Stream: s.compression.Stream}
	}
	return target, err
}

// writeCompressed runs one Archive Media attempt on target through a compressing write Session and
// returns the attempt's error.
func writeCompressed(t *testing.T, exe *executor.Executor, id int64, target *entity.ArchiveMediaTarget, algorithm compression.Algorithm) error {
	t.Helper()
	ctx := context.Background()
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	runner := value.(*jobArchiveRunner)
	compressed := &mediapkg.Compression{Rule: compression.NewRule(algorithm, true, compression.BuiltinExclusions(), nil),
		Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2}}
	outcome := make(chan error, 1)
	require.NoError(t, exe.StartJob(ctx, id, entity.JobKind_JOB_KIND_ARCHIVE, func(attempt context.Context, _ executor.Runner) error {
		err := runner.state.Transition(executor.MediaOperationPreparingMedia)
		if err == nil {
			var session mediapkg.WriteSession
			if session, err = exe.OpenWriteSession(attempt, id, runner.logger, runner.state.MediaWait, target); err == nil {
				err = runner.archivePreparedMedia(attempt, target, &compressedSession{WriteSession: session, compression: compressed}, nil)
			}
		}
		next := executor.MediaOperationWaitingForMedia
		if status, statusErr := executor.ReadJobStatus(context.WithoutCancel(attempt), runner.db); statusErr == nil && status == entity.JobStatus_JOB_STATUS_COMPLETED {
			next = executor.MediaOperationCompleted
		}
		err = errors.Join(err, runner.state.Transition(next))
		outcome <- err
		return err
	}))
	err = <-outcome
	require.Eventually(t, func() bool { return !exe.IsRunning(id) }, 15*time.Second, 10*time.Millisecond)
	return err
}

// compressedFixture writes a compressible file, an excluded extension and a file under the minimum
// into one source directory and prepares their Archive.
func compressedFixture(t *testing.T, exe *executor.Executor) (*executor.Job, map[string][]byte) {
	t.Helper()
	files := map[string][]byte{
		"notes.txt": bytes.Repeat([]byte("archived compressed copy "), 4096),
		"photo.jpg": bytes.Repeat([]byte("already compressed "), 4096),
		"small.txt": []byte("as is"),
	}
	root := filepath.Join(exe.Paths().Source, "compress")
	require.NoError(t, os.Mkdir(root, 0o755))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), content, 0o644))
	}
	job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"compress"}})
	waitIndexed(t, exe, job.ID)
	return job, files
}

// requirePublishedCopies checks the published Positions: the compressible file is a suffixed copy
// whose stored size is its bytes on Media, and the others are stored as is. It returns the
// compressed Position.
func requirePublishedCopies(t *testing.T, exe *executor.Executor, mediaID int64, files map[string][]byte, suffix string) *library.Position {
	t.Helper()
	positions, err := exe.Lib().ListMediaFilePositions(context.Background(), mediaID, "", 100)
	require.NoError(t, err)
	require.Len(t, positions, len(files))
	byName := make(map[string]*library.Position, len(positions))
	for _, position := range positions {
		byName[path.Base(position.Path)] = position
	}
	compressed := byName["notes.txt"+suffix]
	require.NotNil(t, compressed, "the compressible file is stored under its suffix")
	require.Equal(t, int64(len(files["notes.txt"])), compressed.Size)
	require.NotNil(t, compressed.StoredSize)
	require.Less(t, *compressed.StoredSize, compressed.Size)
	written := *compressed.StoredSize
	// The copy records the signature of its stored bytes beside its content signature.
	require.NoError(t, entity.ValidateFileSignature(compressed.StorageMetadata.GetStoredSignature()))
	storedHash, err := entity.SignatureSHA256(compressed.StorageMetadata.GetStoredSignature())
	require.NoError(t, err)
	require.Equal(t, testSignature(storedHash, written), compressed.StorageMetadata.GetStoredSignature())
	for _, name := range []string{"photo.jpg", "small.txt"} {
		plain := byName[name]
		require.NotNil(t, plain, name)
		require.Equal(t, int64(len(files[name])), plain.Size, name)
		require.Nil(t, plain.StoredSize, name)
		require.Empty(t, plain.StorageMetadata.GetStoredSignature(), name)
		written += plain.Size
	}
	media, err := exe.Lib().GetMedia(context.Background(), mediaID)
	require.NoError(t, err)
	require.Equal(t, written, media.WrittenBytes, "written bytes count the stored size of a compressed copy")
	return compressed
}

func TestArchiveStoresCompressedVolumeCopies(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	job, files := compressedFixture(t, exe)
	uuid, mediaID := newTestVolume(t, exe, "compressed")
	require.NoError(t, writeCompressed(t, exe, job.ID, volumeTarget(exe, uuid), compression.Zstd))
	stored, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, stored.Status, stored.Error)

	// The physical copy is the marked compressed stream of the original's bytes.
	position := requirePublishedCopies(t, exe, mediaID, files, ".yatm.zst")
	filename := filepath.Join(volumesOf(exe).Dir(uuid), filepath.FromSlash(position.Path))
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, *position.StoredSize, info.Size())
	entry := &mediapkg.InventoryEntry{Info: info}
	mediapkg.InspectCopy(filename, entry)
	require.Equal(t, position.Size, entry.Info.Size())
	require.Equal(t, position.StoredSize, entry.StoredSize)
	require.Equal(t, "zstd", position.StorageMetadata.GetCompression(), "the Position names the algorithm")
	storedBytes, err := os.ReadFile(filename)
	require.NoError(t, err)
	storedSum := sha256.Sum256(storedBytes)
	require.Equal(t, testSignature(storedSum[:], info.Size()), position.StorageMetadata.GetStoredSignature(), "the signature covers the bytes on Media")
	file, err := os.Open(filename)
	require.NoError(t, err)
	defer file.Close()
	decoded, err := io.ReadAll(compression.NewStreamReader(file))
	require.NoError(t, err)
	require.Equal(t, files["notes.txt"], decoded)
}

func TestArchiveMatchesCompressedLTFSCopiesByStoredSize(t *testing.T) {
	// The final Index lists every file with its length on Tape; a compressed copy matches by its
	// stored size, not its plaintext size.
	ctx := context.Background()
	scripts := fakeTapeScripts(t)
	// The unmount script hashes each file on the Tape before it empties it, so that the test can
	// compare the recorded stored signature with the bytes themselves.
	hashes := t.TempDir()
	scripts.Tapes.Umount = writeTestScript(t, "umount", "hashes='"+hashes+"'"+`
barcode=${TAPE_DIR##*/}
contents=''
block=10
for file in "$MOUNT_POINT"/compress/*; do
  name=${file##*/}
  size=$(wc -c < "$file" | tr -d ' ')
  (sha256sum "$file" 2>/dev/null || shasum -a 256 "$file") | cut -d' ' -f1 > "$hashes/$name"
  contents="$contents<file><name>$name</name><length>$size</length><extentinfo><extent><fileoffset>0</fileoffset><partition>b</partition><startblock>$block</startblock><byteoffset>0</byteoffset><bytecount>$size</bytecount></extent></extentinfo></file>"
  block=$((block + 10))
done
/usr/bin/find "$MOUNT_POINT" -mindepth 1 -delete
printf '%s\n' '<?xml version="1.0" encoding="UTF-8"?>' \
  '<ltfsindex><directory><name>'"$barcode"'</name><contents><directory><name>compress</name><contents>'"$contents"'</contents></directory></contents></directory></ltfsindex>' > "$TAPE_DIR/$barcode.schema"
`)
	exe := setupTestExecutor(t, scripts)
	job, files := compressedFixture(t, exe)
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Name: "fixture", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")}
	require.NoError(t, writeCompressed(t, exe, job.ID, target, compression.LZ4))
	stored, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, stored.Status, stored.Error)

	media, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.NotNil(t, media)
	position := requirePublishedCopies(t, exe, media.ID, files, ".yatm.lz4")
	require.Equal(t, "compress/notes.txt.yatm.lz4", position.Path)
	require.NotNil(t, position.StorageMetadata.GetLtfs(), "the Index extents are attached to the compressed copy")
	onTape, err := os.ReadFile(filepath.Join(hashes, "notes.txt.yatm.lz4"))
	require.NoError(t, err)
	recorded, err := entity.SignatureSHA256(position.StorageMetadata.GetStoredSignature())
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(string(onTape)), hex.EncodeToString(recorded), "the final Index keeps the hash of the bytes on the Tape")
}

func TestLTFSFinalizeMatchesCompressedCopiesByStoredSize(t *testing.T) {
	// A compressed copy's Index length is its stored size; its plaintext size never matches it.
	db := newReconciliationItemDB(t)
	for index, path := range []string{"a.txt.yatm.zst", "b.txt.yatm.zst", "c.txt"} {
		result := &entity.ArchiveCopyResult{SizeBytes: 100, Signature: testSignature(make([]byte, 32), 100)}
		if index < 2 {
			result.StoredSizeBytes = proto.Int64(40)
		}
		require.NoError(t, db.Create(&Item{
			ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: 100,
			TargetPath: path[:5], MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
			Result: result,
		}).Error)
	}
	require.NoError(t, attachCompletedStorage(db, reconciliationIndexEntry("a.txt.yatm.zst", 40)))
	require.NoError(t, attachCompletedStorage(db, reconciliationIndexEntry("b.txt.yatm.zst", 100)))
	require.NoError(t, attachCompletedStorage(db, reconciliationIndexEntry("c.txt", 100)))
	var items []*Item
	require.NoError(t, db.Order("id").Find(&items).Error)
	require.NotNil(t, items[0].Result.Storage, "the stored size matches")
	require.Nil(t, items[1].Result.Storage, "the plaintext size does not match a compressed copy")
	require.NotNil(t, items[2].Result.Storage, "a copy stored as is still matches its size")
}

func TestArchiveNumbersAFileNamedLikeAnotherCompressedCopy(t *testing.T) {
	// a.txt is compressed to a.txt.yatm.zst, the name of another file of the same Archive, so that
	// file takes the next numbered name and both files reach the Volume; b.txt is compressed as usual.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	compressible := bytes.Repeat([]byte("archived compressed copy "), 4096)
	files := map[string][]byte{"a.txt": compressible, "a.txt.yatm.zst": []byte("an original named like a copy"), "b.txt": compressible}
	root := filepath.Join(exe.Paths().Source, "collide")
	require.NoError(t, os.Mkdir(root, 0o755))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), content, 0o644))
	}
	job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"collide"}})
	waitIndexed(t, exe, job.ID)
	uuid, mediaID := newTestVolume(t, exe, "collide")
	written := writeVolumeTarget(t, exe, job.ID, volumeTargetWith(exe, uuid, &entity.CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("zstd"), Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(),
		Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(1)}))
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)

	positions, err := exe.Lib().ListMediaFilePositions(ctx, mediaID, "", 100)
	require.NoError(t, err)
	stored := make(map[string]string, len(positions))
	for _, position := range positions {
		stored[path.Base(position.Path)] = position.StorageMetadata.GetCompression()
	}
	require.Equal(t, map[string]string{"a.txt.yatm.zst": "zstd", "a.txt.yatm.1.zst": "", "b.txt.yatm.zst": "zstd"}, stored)
}

func TestArchiveWritesAnOriginalEndingInACompressionSuffixByTheNormalRules(t *testing.T) {
	// No name keeps an original uncompressed: a file ending in .zst or .lz4 is written as is because the
	// excluded extensions name compressed formats, and a file merely named like a copy is stored under
	// its own name, while an ordinary compressible file is compressed.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	compressible := bytes.Repeat([]byte("archived compressed copy "), 4096)
	files := map[string][]byte{"data.zst": compressible, "data.yatm.lz4": compressible, "notes.txt": compressible}
	root := filepath.Join(exe.Paths().Source, "named")
	require.NoError(t, os.Mkdir(root, 0o755))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), content, 0o644))
	}
	job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"named"}})
	waitIndexed(t, exe, job.ID)
	uuid, mediaID := newTestVolume(t, exe, "named")
	written := writeVolumeTarget(t, exe, job.ID, volumeTargetWith(exe, uuid, &entity.CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("zstd"), Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(),
		Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(1)}))
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)

	positions, err := exe.Lib().ListMediaFilePositions(ctx, mediaID, "", 100)
	require.NoError(t, err)
	stored := make(map[string]string, len(positions))
	for _, position := range positions {
		stored[path.Base(position.Path)] = position.StorageMetadata.GetCompression()
	}
	require.Equal(t, map[string]string{"data.zst": "", "data.yatm.lz4": "", "notes.txt.yatm.zst": "zstd"}, stored)
}
