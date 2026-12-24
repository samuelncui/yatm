package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// discBurnFixture stands in for a Disc device and its scripts. The loaded disc is an image file that
// is blank while empty; the burn reads every listed file when it runs, as a burner does, keeps the
// list, and writes the burned tree beside the image, which the mount script copies back.
type discBurnFixture struct {
	exe    *executor.Executor
	device string
	work   string
}

func newDiscBurnFixture(t *testing.T) *discBurnFixture {
	return newDiscBurnFixtureWithCapacity(t, 104857600)
}

// newDiscBurnFixtureWithCapacity loads a blank disc of the given capacity in bytes.
func newDiscBurnFixtureWithCapacity(t *testing.T, capacity int64) *discBurnFixture {
	t.Helper()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("TMPDIR", t.TempDir())
	device := filepath.Join(work, "disc.img")
	scripts := executor.Scripts{Discs: devicepkg.DiscScripts{
		Info: writeTestScript(t, "disc_info", strings.ReplaceAll(`if [ -s "$DEVICE" ]; then
	type= uuid= label=
	while IFS='=' read -r key value; do
		case "$key" in TYPE) type=$value ;; UUID) uuid=$value ;; LABEL) label=$value ;; esac
	done < "$DEVICE"
	printf '{"identity":"%s","format":"%s","label":"%s","blank":false}\n' "$uuid" "$type" "$label" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":CAPACITY}\n' > "$OUT"
fi`, "CAPACITY", strconv.FormatInt(capacity, 10))),
		Burn: writeTestScript(t, "disc_burn", fmt.Sprintf(`work=%q
[ ! -s "$DEVICE" ]
cp "$FILE_LIST" "$work/list"
tree="$DEVICE.tree"
rm -rf "$tree"
mkdir "$tree"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$tree/$(dirname "$disc")"
	cp "$source" "$tree/$disc"
done < "$FILE_LIST"
if [ -e "$work/append-frame" ]; then
	# A skippable frame decodes to nothing, so only the stored bytes differ.
	printf '\120\052\115\030\000\000\000\000' >> "$(find "$tree" -name '*.yatm.zst' | head -n 1)"
fi
if [ -e "$work/flip-byte" ]; then
	file=$(find "$tree" -name '*.yatm.zst' | head -n 1)
	printf '\377' | dd of="$file" bs=1 seek=40 count=1 conv=notrunc 2>/dev/null
fi
printf 'TYPE=iso9660\nUUID=%%s\nLABEL=%%s\n' "$MEDIA_IDENTITY" "$MEDIA_NAME" > "$DEVICE"`, work)),
		Mount:  writeTestScript(t, "disc_mount", `cp -Rp "$DEVICE.tree"/. "$MOUNT_POINT"/`),
		Umount: writeTestScript(t, "disc_umount", `rm -rf "$MOUNT_POINT"/*`),
	}}
	return &discBurnFixture{exe: setupTestExecutorWithDiscs(t, scripts, nil, []string{device}), device: device, work: work}
}

func (f *discBurnFixture) flag(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(f.work, name), nil, 0o644))
}

// burn writes the Job to the fixture's disc and returns the settled Job.
func (f *discBurnFixture) burn(t *testing.T, id int64, compression *entity.CompressionOptions, readBack bool) *executor.Job {
	t.Helper()
	ctx := context.Background()
	_, err := (&service{exe: f.exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id: id, Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Device: f.device, Name: "Burned", ReadBack: proto.Bool(readBack), Compression: compression},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !f.exe.IsRunning(id) }, 15*time.Second, 10*time.Millisecond)
	job, err := f.exe.GetJob(ctx, id)
	require.NoError(t, err)
	return job
}

// media returns the Disc the burn created.
func (f *discBurnFixture) media(t *testing.T) *library.Media {
	t.Helper()
	image, err := os.ReadFile(f.device)
	require.NoError(t, err)
	_, identity, _ := strings.Cut(strings.SplitN(string(image), "\n", 3)[1], "UUID=")
	media, err := f.exe.Lib().GetMediaByIdentity(context.Background(), entity.MediaKind_MEDIA_KIND_DISC, identity)
	require.NoError(t, err)
	require.NotNil(t, media)
	return media
}

// list returns the burn's path list as Media path to the file the burn read.
func (f *discBurnFixture) list(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.work, "list"))
	require.NoError(t, err)
	listed := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(data), "\n"), "\n") {
		disc, source, ok := strings.Cut(line, "\t")
		require.True(t, ok, line)
		listed[disc] = source
	}
	return listed
}

func zstdOn() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(16),
	}
}

func TestDiscBurnWithCompressionStagesOnlyCompressedCopies(t *testing.T) {
	f := newDiscBurnFixture(t)
	job, files := compressedFixture(t, f.exe)
	written := f.burn(t, job.ID, zstdOn(), true)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	media := f.media(t)

	// The compressed copy has the suffixed name and the Library's algorithm, stored size and stored
	// signature; the others are stored as is. Nothing on the Disc carries a marker.
	position := requirePublishedCopies(t, f.exe, media.ID, files, ".yatm.zst")
	require.Equal(t, "compress/notes.txt.yatm.zst", position.Path)
	require.Equal(t, "zstd", position.StorageMetadata.GetCompression())

	// The burn read the original of each plain copy and the staged file of the compressed one, which
	// is gone once the burn ends.
	listed := f.list(t)
	require.Len(t, listed, 3)
	for _, name := range []string{"photo.jpg", "small.txt"} {
		require.Equal(t, filepath.Join(f.exe.Paths().Source, "compress", name), listed["compress/"+name], name)
	}
	staged := listed["compress/notes.txt.yatm.zst"]
	require.Contains(t, staged, "disc-burn-")
	require.NoFileExists(t, staged)

	// The burned tree holds the stored bytes, which decode to the original, and the original bytes.
	burned, err := os.Open(filepath.Join(f.device+".tree", "compress", "notes.txt.yatm.zst"))
	require.NoError(t, err)
	defer burned.Close()
	info, err := burned.Stat()
	require.NoError(t, err)
	require.Equal(t, *position.StoredSize, info.Size())
	var decoded bytes.Buffer
	_, err = decoded.ReadFrom(compression.NewStreamReader(burned))
	require.NoError(t, err)
	require.Equal(t, files["notes.txt"], decoded.Bytes())
	plain, err := os.ReadFile(filepath.Join(f.device+".tree", "compress", "photo.jpg"))
	require.NoError(t, err)
	require.Equal(t, files["photo.jpg"], plain)
}

func TestDiscBurnWithoutCompressionListsEveryOriginal(t *testing.T) {
	f := newDiscBurnFixture(t)
	job, files := compressedFixture(t, f.exe)
	off := zstdOn()
	off.Enabled = proto.Bool(false)
	written := f.burn(t, job.ID, off, true)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	media := f.media(t)

	listed := f.list(t)
	require.Len(t, listed, 3)
	positions, err := f.exe.Lib().ListMediaFilePositions(context.Background(), media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 3)
	for _, position := range positions {
		require.Nil(t, position.StoredSize, position.Path)
		require.Empty(t, position.StorageMetadata.GetCompression(), position.Path)
		name := filepath.Base(position.Path)
		require.Equal(t, int64(len(files[name])), position.Size, name)
		require.Equal(t, filepath.Join(f.exe.Paths().Source, "compress", name), listed[position.Path], "plain copies are read from their originals")
	}
}

func TestDiscBurnReadBackChecksTheStoredBytesOfCompressedCopies(t *testing.T) {
	for _, damage := range []string{"append-frame", "flip-byte"} {
		t.Run(damage, func(t *testing.T) {
			// A skippable frame leaves the content intact and changes only the stored bytes; a flipped
			// byte changes the content or fails to decode. Either way the copy is not confirmed, and the
			// others are kept.
			f := newDiscBurnFixture(t)
			job, files := compressedFixture(t, f.exe)
			f.flag(t, damage)
			written := f.burn(t, job.ID, zstdOn(), true)
			require.NotEqual(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status)
			media := f.media(t)
			positions, err := f.exe.Lib().ListMediaFilePositions(context.Background(), media.ID, "", 10)
			require.NoError(t, err)
			kept := map[string]bool{}
			for _, position := range positions {
				kept[filepath.Base(position.Path)] = true
			}
			require.Equal(t, map[string]bool{"photo.jpg": true, "small.txt": true}, kept)
			require.Len(t, files, 3)
		})
	}
}

func TestDiscBurnWithCompressionTakesMoreThanThePlaintextBoundAllows(t *testing.T) {
	// The disc holds 12 MiB after its fixed overhead. Thirty compressible 2 MiB files total 60 MiB,
	// five times the disc, yet each reserves its codec bound only until its encoder closes, so
	// refused files wait for the open copies to return their reservation and are then admitted.
	// The incompressible files after them fill what is left, and the first of them that does not
	// fit stops the Disc with the rest pending.
	const (
		capacity     = 16 << 20
		zeroFiles    = 30
		zeroBytes    = 2 << 20
		randomFiles  = 20
		randomBytes  = 1 << 20
		blockBytes   = 2048
		overheadByte = 4 << 20
	)
	f := newDiscBurnFixtureWithCapacity(t, capacity)
	root := filepath.Join(f.exe.Paths().Source, "fill")
	require.NoError(t, os.Mkdir(root, 0o755))
	for i := range zeroFiles {
		file, err := os.Create(filepath.Join(root, fmt.Sprintf("a%02d.txt", i)))
		require.NoError(t, err)
		require.NoError(t, file.Truncate(zeroBytes))
		require.NoError(t, file.Close())
	}
	for i := range randomFiles {
		data := make([]byte, randomBytes)
		_, err := rand.Read(data)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("b%02d.txt", i)), data, 0o644))
	}
	job := createArchiveJob(t, f.exe, &archiveTestSource{Base: f.exe.Paths().Source, Path: []string{"fill"}})
	waitIndexed(t, f.exe, job.ID)

	written := f.burn(t, job.ID, zstdOn(), false)
	require.NotEqual(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, "the incompressible files do not all fit")
	media := f.media(t)
	positions, err := f.exe.Lib().ListMediaFilePositions(context.Background(), media.ID, "", 1000)
	require.NoError(t, err)

	var plaintext, stored, used int64
	var compressed, plain int
	for _, position := range positions {
		plaintext += position.Size
		size := position.Size
		if position.StoredSize != nil {
			size = *position.StoredSize
		}
		stored += size
		used += (size+blockBytes-1)/blockBytes*blockBytes + blockBytes
		if strings.HasPrefix(filepath.Base(position.Path), "a") {
			// A refused, offered-again file claimed no name, so no copy took a number.
			require.Regexp(t, `^a\d\d\.txt\.yatm\.zst$`, filepath.Base(position.Path))
			compressed++
		} else {
			plain++
		}
	}
	require.Equal(t, zeroFiles, compressed, "every compressible file fits once earlier copies return their reservation")
	require.Positive(t, plain, "the incompressible files fill the disc until one does not fit")
	require.Less(t, plain, randomFiles)
	require.LessOrEqual(t, used, int64(capacity-overheadByte), "nothing exceeds the disc")
	require.Greater(t, plaintext, int64(capacity), "the disc holds more plaintext than its capacity")
	t.Logf("Disc fill: %d compressed + %d plain files, plaintext %d bytes, stored %d bytes, disc cost %d of %d bytes",
		compressed, plain, plaintext, stored, used, int64(capacity-overheadByte))
	require.Greater(t, used, int64(capacity-overheadByte)*3/4, "the disc ends nearly full")
}

func TestDiscBurnStagesCompressedCopiesBesideAFolderNamedLikeThePathList(t *testing.T) {
	// The path list is not in the staged tree, so a Library folder named path-list does not meet it.
	f := newDiscBurnFixture(t)
	root := filepath.Join(f.exe.Paths().Source, "path-list")
	require.NoError(t, os.Mkdir(root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "notes.txt"), bytes.Repeat([]byte("path list folder "), 4096), 0o644))
	job := createArchiveJob(t, f.exe, &archiveTestSource{Base: f.exe.Paths().Source, Path: []string{"path-list"}})
	waitIndexed(t, f.exe, job.ID)

	written := f.burn(t, job.ID, zstdOn(), true)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, written.Status, written.Error)
	require.Contains(t, f.list(t), "path-list/notes.txt.yatm.zst")
	require.FileExists(t, filepath.Join(f.device+".tree", "path-list", "notes.txt.yatm.zst"))
}

func TestDiscIsNotBurnedAfterAnotherStopThanItsCapacity(t *testing.T) {
	// A file that does not fit is refused while the files before it are still to be copied. When the copy then
	// ends because its results cannot be recorded, the disc stays blank and every file pending.
	f := newDiscBurnFixtureWithCapacity(t, 32<<20)
	root, files := publishOriginals(t, f.exe, "a.txt", "b.txt", "z.txt")
	require.NoError(t, os.Truncate(filepath.Join(root, "z.txt"), 1<<30))
	id := createTargetJob(t, f.exe, nil, files...).ID
	value, err := f.exe.GetJobRunner(t.Context(), id)
	require.NoError(t, err)
	require.NoError(t, value.(*jobArchiveRunner).db.Callback().Update().Before("gorm:update").Register("test:stage", func(tx *gorm.DB) {
		if _, batch := tx.Statement.Clauses["FROM"]; batch {
			_ = tx.AddError(errors.New("results cannot be recorded"))
		}
	}))

	job := f.burn(t, id, zstdOn(), false)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Contains(t, job.Error, "results cannot be recorded")
	require.Contains(t, job.Error, "Disc not burned after the write stopped")
	require.NoFileExists(t, filepath.Join(f.work, "list"))
	for name, status := range archivedStates(t, f.exe, id) {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, status, name)
	}
}

func TestAFullDiscNamesTheOriginalThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	// The file that does not fit is known before the one ahead of it is opened; the Job states both.
	f := newDiscBurnFixtureWithCapacity(t, 32<<20)
	root, files := publishOriginals(t, f.exe, "a.txt", "b.txt", "z.txt")
	require.NoError(t, os.Truncate(filepath.Join(root, "z.txt"), 1<<30))
	require.NoError(t, os.Chmod(filepath.Join(root, "b.txt"), 0))
	id := createTargetJob(t, f.exe, nil, files...).ID

	job := f.burn(t, id, zstdOn(), false)
	require.Contains(t, job.Error, "b.txt")
	require.Contains(t, job.Error, "permission denied")
	require.Contains(t, job.Error, "z.txt")
	require.Contains(t, job.Error, "does not fit")
	require.Equal(t, map[string]entity.CopyStatus{"a.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED,
		"b.txt": entity.CopyStatus_COPY_STATUS_PENDING, "z.txt": entity.CopyStatus_COPY_STATUS_PENDING}, archivedStates(t, f.exe, id))
}
