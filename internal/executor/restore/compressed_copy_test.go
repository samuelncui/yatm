package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// encodedItem copies one source through a compressed target's encoder, as an Archive copy does.
type encodedItem struct {
	*transfer.SimpleJob
	target media.TargetRef
}

func (i *encodedItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return i.target.Encoder()
}

// writeCompressedCopy runs a real transfer copy of plain to target through the codec, leaving the
// signature entry that marks it, and returns its stored size.
func writeCompressedCopy(t *testing.T, target string, plain []byte) int64 {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, plain, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	algorithm := algorithmNamed(target)
	ref := media.TargetRef{Path: target, Encoding: &media.Encoding{Stream: compression.StreamOptions{Algorithm: algorithm, Workers: 2}}}
	var failure error
	stream, err := transfer.NewStream(t.Context(), func(results []transfer.Result) error {
		for _, result := range results {
			failure = errors.Join(failure, result.Err)
			for _, written := range result.Targets {
				failure = errors.Join(failure, written.Err)
			}
		}
		return nil
	}, transfer.WithHashPolicy(transfer.HashRead))
	require.NoError(t, err)
	require.NoError(t, stream.Submit(&encodedItem{SimpleJob: &transfer.SimpleJob{Path: source, Dsts: []string{target}}, target: ref}))
	require.NoError(t, stream.Close())
	require.NoError(t, stream.Wait())
	require.NoError(t, failure)
	info, err := os.Stat(target)
	require.NoError(t, err)
	return info.Size()
}

func compressedPlain(name string) []byte {
	return bytes.Repeat([]byte("restored compressed copy "+name+" "), 2048)
}

// setupCompressedRestore stores each named file on a new Volume as a real compressed copy under the
// media path the map gives, publishes it with its stored size as the saved version of a File of the
// plain name, and freezes one Restore Job over those versions.
func setupCompressedRestore(t *testing.T, allowDamaged bool, files map[string]string) (*jobRestoreRunner, *entity.ReadMediaTarget, string) {
	t.Helper()
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	_, identity, root := volumesOf(exe).Add(t, "compressed", false)
	stored := &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: "compressed",
		Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}
	var versions []int64
	for name, mediaPath := range files {
		plain := compressedPlain(name)
		size := writeCompressedCopy(t, filepath.Join(root, mediaPath), plain)
		file, err := lib.CreateArchiveFile(ctx, name)
		require.NoError(t, err)
		hash := sha256.Sum256(plain)
		stored, err = lib.CommitMedia(ctx, stored, func(_ context.Context, yield func(*library.MediaFile) error) error {
			return yield(&library.MediaFile{Path: mediaPath, Size: int64(len(plain)), StoredSize: proto.Int64(size),
				StorageMetadata: &entity.StorageMetadata{Compression: string(algorithmNamed(mediaPath))},
				Mode:            0o644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0), Hash: hash[:],
				Expected: &entity.ExpectedFile{FileId: file.ID, SizeBytes: int64(len(plain)), Signature: testSignature(hash[:], int64(len(plain))), Mode: 0o644, MtimeNs: time.Unix(1, 0).UnixNano()}})
		})
		require.NoError(t, err)
		version, err := lib.LatestFileVersion(ctx, file.ID)
		require.NoError(t, err)
		versions = append(versions, version.ID)
	}
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: versions, AllowDamagedCopies: allowDamaged,
		Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	return value.(*jobRestoreRunner), readVolumeTarget(exe, identity), root
}

// runRestore runs one Restore Media attempt and returns the settled Job.
func runRestore(t *testing.T, runner *jobRestoreRunner, target *entity.ReadMediaTarget) *executor.Job {
	t.Helper()
	ctx := context.Background()
	_, err := (&service{exe: runner.exe}).RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: runner.job.ID, Target: target})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !runner.exe.IsRunning(runner.job.ID) }, 15*time.Second, 10*time.Millisecond)
	job, err := runner.exe.GetJob(ctx, runner.job.ID)
	require.NoError(t, err)
	return job
}

// restoredOutputs returns each item's output row by the name its Archive File was created with.
func restoredOutputs(t *testing.T, runner *jobRestoreRunner) map[string]File {
	t.Helper()
	var outputs []File
	require.NoError(t, runner.db.Find(&outputs).Error)
	byName := make(map[string]File, len(outputs))
	for _, output := range outputs {
		name, found := strings.CutPrefix(output.Selected.GetDesiredPath(), "Unforged/Archive/")
		require.True(t, found, output.Selected.GetDesiredPath())
		byName[name] = output
	}
	return byName
}

func TestRestoreDecodesCompressedVolumeCopies(t *testing.T) {
	// Copies whose Positions record a stored size are decoded with the plaintext size the Library
	// records, so the output holds the original bytes and is verified.
	runner, target, _ := setupCompressedRestore(t, false, map[string]string{
		"docs/notes.txt": "docs/notes.txt.yatm.zst", "docs/table.csv": "docs/table.csv.yatm.lz4",
	})
	var copies []Copy
	require.NoError(t, runner.db.Find(&copies).Error)
	for _, copy := range copies {
		require.NotNil(t, copy.PlacementDetail.StoredSize, "the frozen copy keeps the Position's stored size")
	}
	job := runRestore(t, runner, target)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
	outputs := restoredOutputs(t, runner)
	require.Len(t, outputs, 2)
	for name, output := range outputs {
		require.Equal(t, output.Selected.GetDesiredPath(), output.Path)
		require.True(t, output.ResultCompleted, name)
		require.False(t, output.ResultDamaged, name)
		content, err := os.ReadFile(runner.restoreTarget(output.Path))
		require.NoError(t, err)
		require.Equal(t, compressedPlain(name), content, name)
	}
}

func TestRestoreOrdersCompressedLTFSCopiesWithoutExtentsByStart(t *testing.T) {
	// Compressed copies without recorded extents read in the order of their reported starts, and the
	// native reads decode them.
	files := map[string][]byte{}
	for _, name := range []string{"a.yatm.zst", "b.yatm.lz4", "c.yatm.zst", "d.yatm.lz4"} {
		files[name] = compressedPlain(name)
	}
	runner, _, copies := setupVolumeRestore(t, "ltfs-compressed", files)
	session := &ltfsNativeRestoreSession{root: t.TempDir(), provider: ltfsRestoreProvider(t), starts: map[string][]byte{}}
	starts := map[string]uint64{"a.yatm.zst": 80, "b.yatm.lz4": 20, "c.yatm.zst": 10, "d.yatm.lz4": 120}
	for _, copy := range copies {
		stored := writeCompressedCopy(t, filepath.Join(session.root, copy.MediaPath), files[copy.MediaPath])
		require.NotEqual(t, int64(len(files[copy.MediaPath])), stored)
		row := Copy{PlacementOrder: []byte{}, PlacementDetail: &entity.RestoreCopyPlacement{
			StorageMetadata: &entity.StorageMetadata{Compression: string(algorithmNamed(copy.MediaPath))}, StoredSize: proto.Int64(stored)}}
		require.NoError(t, runner.db.Model(&Copy{}).Where("id = ?", copy.ID).
			Select("placement_order", "placement_detail").Updates(&row).Error)
		session.starts[copy.MediaPath] = ltfsStartKey(starts[copy.MediaPath])
	}
	require.NoError(t, consumeLTFSRestore(t, runner, session, copies[0].MediaID, 1))
	require.Equal(t, []string{"c.yatm.zst", "b.yatm.lz4", "a.yatm.zst", "d.yatm.lz4"}, session.resolved)

	var outputs []File
	require.NoError(t, runner.db.Find(&outputs).Error)
	require.Len(t, outputs, 4)
	for _, output := range outputs {
		require.Equal(t, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, output.OutputStage)
		require.False(t, output.ResultDamaged)
	}
	for _, copy := range copies {
		actual, err := os.ReadFile(runner.restoreTarget(copy.TargetPath))
		require.NoError(t, err)
		require.Equal(t, files[copy.MediaPath], actual)
	}
}

// corruptCopy flips one byte inside a compressed copy so that decoding fails, keeping its size, and
// returns the corrupted stored bytes.
func corruptCopy(t *testing.T, filename string) []byte {
	t.Helper()
	content, err := os.ReadFile(filename)
	require.NoError(t, err)
	content[len(content)/2] ^= 0xff
	require.NoError(t, os.WriteFile(filename, content, 0o644))
	return content
}

func TestRestoreFailsAnUndecodableCompressedCopyWithoutOutput(t *testing.T) {
	// A compressed copy that cannot be decoded is a failed read of that copy, whether or not damaged
	// copies are allowed: nothing is written, including no stored bytes, and the copy stays pending
	// for another copy or Media choice.
	for _, allowDamaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow damaged=%t", allowDamaged), func(t *testing.T) {
			runner, target, root := setupCompressedRestore(t, allowDamaged, map[string]string{
				"docs/notes.txt": "docs/notes.txt.yatm.zst", "docs/table.csv": "docs/table.csv.yatm.lz4",
			})
			corruptCopy(t, filepath.Join(root, "docs", "notes.txt.yatm.zst"))
			job := runRestore(t, runner, target)
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
			require.Contains(t, job.Error, "encoded content cannot be decoded")

			outputs := restoredOutputs(t, runner)
			output := outputs["docs/notes.txt"]
			require.False(t, output.ResultCompleted)
			require.NotEqual(t, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, output.OutputStage)
			require.Contains(t, output.ResultDetail.GetMessage(), "encoded content cannot be decoded")
			requireNoOutput(t, runner, output.Selected.GetDesiredPath(), output.Selected.GetDesiredPath()+".yatm.zst")
			var copy Copy
			require.NoError(t, runner.db.First(&copy, "item_id = ?", output.ItemID).Error)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, copy.Status)
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, copy.HealthDetail.GetStatus())

			// The other copy restores normally.
			restored := outputs["docs/table.csv"]
			require.False(t, restored.ResultDamaged)
			content, err := os.ReadFile(runner.restoreTarget(restored.Path))
			require.NoError(t, err)
			require.Equal(t, compressedPlain("docs/table.csv"), content)
		})
	}
}

// tarMemberSession stands in for a tar read Session whose compressed members do not decode: a content
// read fails as a tar member's frame damage does.
type tarMemberSession struct {
	media.ReadSession
	info os.FileInfo
}

func (*tarMemberSession) Capabilities() media.Capabilities {
	return media.Capabilities{Read: media.AccessSequential}
}

func (*tarMemberSession) ReadOrder(ctx context.Context) (media.ReadOrderProvider, string, error) {
	return media.RandomAccessOrder{}.ReadOrder(ctx)
}

func (*tarMemberSession) ReadOrderPlanned(entity.TapeReadOrder, string) {}

func (*tarMemberSession) OrderKey(media.ReadRequest) ([]byte, error) { return nil, nil }

func (s *tarMemberSession) Source(request media.ReadRequest) (media.SourceRef, error) {
	return media.SourceRef{Content: damagedMember{info: s.info}}, nil
}

// damagedMember is a compressed tar member whose frames fail to decode partway through its read.
type damagedMember struct {
	info os.FileInfo
}

func memberDamage() error {
	return fmt.Errorf("%w, %w", transfer.ErrMemberSettled, compression.ErrCorrupt)
}

func (m damagedMember) Open(context.Context) (fs.File, error) {
	return &damagedMemberReader{info: m.info}, nil
}

type damagedMemberReader struct {
	info os.FileInfo
	read bool
}

func (r *damagedMemberReader) Stat() (fs.FileInfo, error) { return r.info, nil }

func (r *damagedMemberReader) Read(data []byte) (int, error) {
	if !r.read {
		r.read = true
		return copy(data, "partial"), nil
	}
	return 0, memberDamage()
}

func (r *damagedMemberReader) Close() error { return nil }

// setupTarMembers freezes a Restore of files whose copies are compressed tar members, in the order of
// names, with damaged copies allowed as allowDamaged says, and a session whose members do not decode.
func setupTarMembers(t *testing.T, allowDamaged bool, names []string, content []byte) (*jobRestoreRunner, map[string]*copyCandidate, *tarMemberSession) {
	t.Helper()
	// Distinct content keeps one saved version and one copy per file; empty content serves one file.
	files := make(map[string][]byte, len(names))
	for _, name := range names {
		files[name] = content
		if len(content) > 0 {
			files[name] = append(append([]byte{}, content...), name...)
		}
	}
	runner, _, candidates := setupVolumeRestore(t, "tar-members", files)
	runner.allowDamaged = allowDamaged
	stored := bytes.Repeat([]byte("stored zstd frames "), 20)
	byName := make(map[string]*copyCandidate, len(candidates))
	for _, candidate := range candidates {
		byName[candidate.MediaPath] = candidate
	}
	for i, name := range names {
		start := uint64(1024 * (i + 1) * 4)
		locator := &entity.TarMetadata{TapeFile: 1, OffsetBytes: start, EndOffsetBytes: start + uint64(len(stored))}
		metadata := entity.WithCompression(locator.Pack(), "zstd")
		row := Copy{PlacementOrder: entity.StorageOrder(metadata),
			PlacementDetail: &entity.RestoreCopyPlacement{StorageMetadata: metadata, StoredSize: proto.Int64(int64(len(stored)))}}
		require.NoError(t, runner.db.Model(&Copy{}).Where("id = ?", byName[name].ID).
			Select("placement_order", "placement_detail").Updates(&row).Error)
	}
	metadataPath := filepath.Join(t.TempDir(), "member")
	require.NoError(t, os.WriteFile(metadataPath, content, 0o644))
	info, err := os.Stat(metadataPath)
	require.NoError(t, err)
	return runner, byName, &tarMemberSession{info: info}
}

// readTarMembers runs the planned read of an attempt through session and returns its buffer, feed and
// error.
func readTarMembers(t *testing.T, runner *jobRestoreRunner, session *tarMemberSession, mediaID int64) (*copyBuffer, *copyItems, error) {
	t.Helper()
	ctx := context.Background()
	buffer := startTestBuffer(t, runner)
	items := &copyItems{failures: new(media.ReadFailures), runner: runner, mediaID: mediaID, session: session, batch: 1}
	engine, err := transfer.NewStream(ctx, buffer.onResults, transfer.WithHashPolicy(transfer.HashReadRefresh), transfer.Overwrite(true),
		transfer.SetFromDevice(media.DeviceOptions(session.Capabilities().Read)...))
	require.NoError(t, err)
	return buffer, items, errors.Join(items.consume(ctx, engine), buffer.Close())
}

// restoredFile returns an item's output row.
func restoredFile(t *testing.T, runner *jobRestoreRunner, itemID int64) File {
	t.Helper()
	var output File
	require.NoError(t, runner.db.First(&output, itemID).Error)
	return output
}

// requireNoOutput checks that no file is left under any of the relative output names.
func requireNoOutput(t *testing.T, runner *jobRestoreRunner, names ...string) {
	t.Helper()
	for _, name := range names {
		_, err := os.Lstat(runner.restoreTarget(name))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}
}

func TestRestoreFailsAnUndecodableCompressedTarMemberWithoutOutput(t *testing.T) {
	// A compressed tar member whose frames do not decode fails its file whether or not damaged copies
	// are allowed: no output is left and the copy stays pending.
	for _, allowDamaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow damaged=%t", allowDamaged), func(t *testing.T) {
			runner, candidates, session := setupTarMembers(t, allowDamaged, []string{"member.txt"}, []byte("restored tar member content"))
			candidate := candidates["member.txt"]
			_, _, readErr := readTarMembers(t, runner, session, candidate.MediaID)
			require.ErrorIs(t, readErr, compression.ErrCorrupt)
			output := restoredFile(t, runner, candidate.ItemID)
			require.False(t, output.ResultDamaged)
			require.Equal(t, candidate.TargetPath, output.Path)
			require.NotEqual(t, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, output.OutputStage)
			requireNoOutput(t, runner, candidate.TargetPath, candidate.TargetPath+".yatm.zst")
			var copy Copy
			require.NoError(t, runner.db.First(&copy, candidate.ID).Error)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, copy.Status)
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, copy.HealthDetail.GetStatus())
		})
	}
}

// algorithmNamed returns the algorithm a test fixture's name ends with; fixtures are named by it,
// while the product decides from a copy's signature entry alone.
func algorithmNamed(name string) compression.Algorithm {
	if strings.HasSuffix(name, compression.Suffix(compression.LZ4)) {
		return compression.LZ4
	}
	return compression.Zstd
}

func TestRestoreDecodesCompressedDiscCopies(t *testing.T) {
	// A Disc has no markers, so its compressed copy is known by the Library's algorithm and stored
	// size alone: the mounted copy decodes to the recorded plaintext and the output is verified.
	ctx := context.Background()
	base, lib := setupTestExecutor(t)
	identity := "2024-03-04-05-06-07-08"
	device := disctest.WriteDisc(t, identity, "PHOTOS")
	mediaPath := "docs/notes.txt.yatm.zst"
	plain := compressedPlain("docs/notes.txt")
	hostCopy := filepath.Join(t.TempDir(), "notes.txt.yatm.zst")
	size := writeCompressedCopy(t, hostCopy, plain)
	// The disc filesystem keeps no extended attributes, so the mount carries the bytes only.
	mount := filepath.Join(t.TempDir(), "disc_mount")
	require.NoError(t, os.WriteFile(mount, []byte(fmt.Sprintf("#!/bin/sh\nset -eu\nmkdir -p \"$MOUNT_POINT/docs\"\ncat '%s' > \"$MOUNT_POINT/%s\"\n", hostCopy, mediaPath)), 0o755))
	umount := filepath.Join(t.TempDir(), "disc_umount")
	require.NoError(t, os.WriteFile(umount, []byte("#!/bin/sh\nset -eu\nrm -rf \"$MOUNT_POINT\"/*\n"), 0o755))
	t.Setenv("TMPDIR", t.TempDir())
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "executor.db"))
	require.NoError(t, err)
	exe := executor.NewWithCatalog(db, db, lib, base.Settings(), nil, []string{device}, base.Paths(),
		executor.Scripts{Discs: devicepkg.DiscScripts{Info: disctest.DiscInfo(t), Mount: mount, Umount: umount}}, nil)
	require.NoError(t, exe.AutoMigrate())

	file, err := lib.CreateArchiveFile(ctx, "docs/notes.txt")
	require.NoError(t, err)
	hash := sha256.Sum256(plain)
	_, err = lib.CommitMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Name: "photos", Profile: entity.NewDiscProfile("PHOTOS")},
		func(_ context.Context, yield func(*library.MediaFile) error) error {
			return yield(&library.MediaFile{Path: mediaPath, Size: int64(len(plain)), StoredSize: proto.Int64(size),
				StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}, Mode: 0o644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0), Hash: hash[:],
				Expected: &entity.ExpectedFile{FileId: file.ID, SizeBytes: int64(len(plain)), Signature: testSignature(hash[:], int64(len(plain))), Mode: 0o644, MtimeNs: time.Unix(1, 0).UnixNano()}})
		})
	require.NoError(t, err)
	version, err := lib.LatestFileVersion(ctx, file.ID)
	require.NoError(t, err)
	job, err := Create(ctx, exe, 0, &entity.RestoreJobSpec{FileVersionIds: []int64{version.ID}, Destination: &entity.RestoreDestination{LocationId: 1}})
	require.NoError(t, err)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)

	_, err = (&service{exe: exe}).RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: job.ID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 15*time.Second, 10*time.Millisecond)
	settled, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, settled.Status, settled.Error)
	outputs := restoredOutputs(t, runner)
	require.Len(t, outputs, 1)
	output := outputs["docs/notes.txt"]
	require.True(t, output.ResultCompleted)
	require.False(t, output.ResultDamaged)
	content, err := os.ReadFile(runner.restoreTarget(output.Path))
	require.NoError(t, err)
	require.Equal(t, plain, content)
}
