//go:build linux || darwin

package archive_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/executor"
	_ "github.com/samuelncui/yatm/internal/executor/archive"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	_ "github.com/samuelncui/yatm/internal/executor/restore"
	_ "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const transferTapeDevice = "/dev/nst0"

// transferText is the repeated half of the fixture content.
var transferText = bytes.Repeat([]byte("YATM transfer benchmark fixture text. "), 27)[:1024]

// transferScale is one fixture size class: count files of size bytes under the directory name.
type transferScale struct {
	name  string
	count int
	size  int64
}

// transferSource is a generated fixture: the SHA-256 of each file by its slash path under root.
type transferSource struct {
	transferScale
	root   string
	hashes map[string][32]byte
}

func (s *transferSource) bytes() int64 { return int64(s.count) * s.size }

// archivedFile is one fixture file an Archive wrote: its path under the fixture root and its
// Library path, which is also its path under a restore Location.
type archivedFile struct{ name, target string }

// transferGroup is one Media kind, fixture and Compression choice with its own Catalog, Executor and
// services. Each stage times only its own Job; a stage whose Archive did not run archives untimed.
type transferGroup struct {
	source      *transferSource
	compression *entity.CompressionOptions
	exe         *executor.Executor
	settings    *settingspkg.Module
	jobs        entity.JobServiceClient
	archives    entity.ArchiveJobServiceClient
	restores    entity.RestoreJobServiceClient
	scans       entity.ScanJobServiceClient
	media       entity.MediaServiceClient
	sourceID    int64
	destination int64
	restoreRoot string
	device      string
	// drive is the stand-in Tape drive of a tar Tape group; nil for a Volume group.
	drive *tapetest.Drive
	// volumeDir holds the files of a Volume group's filesystem.
	volumeDir string
	// mediaID, libraryDir and archived describe the completed Archive: its Media, the Library
	// directory of the fixture, and each written file by its path on the Media.
	mediaID    int64
	libraryDir string
	archived   map[string]archivedFile
}

// transferDrive is the stand-in drive with 2 MiB block and transfer limits, so the default 512 KiB
// tar records fit as on a real drive.
type transferDrive struct{ *tapetest.Drive }

func (d transferDrive) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := d.Drive.Open(identity)
	if err != nil {
		return nil, err
	}
	limits := []byte{0, 0x20, 0, 0, 0, 0}
	return &tapetest.BoundedTransport{Limit: 2 << 20, Transport: &tapetest.ScriptedTransport{Transport: transport,
		Respond: func(ctx context.Context, command tape.Command) (tape.Response, error) {
			if command.CDB[0] != 0x05 {
				return transport.Execute(ctx, command)
			}
			copy(command.Data, limits)
			return tape.Response{Completed: true, Residual: int32(len(command.Data) - len(limits))}, nil
		}}}, nil
}

// BenchmarkTransfer measures the throughput of real Archive, Restore and Media Scan Jobs, driven through
// the gRPC services, on a tar Tape in the stand-in drive and a Volume on the stand-in Hard disk, for each
// write Compression choice and for large and small files. Run it with -benchtime=1x: every Job changes
// the Catalog. YATM_TRANSFER_BENCH_SCALE=small shrinks the fixtures for a quick check.
func BenchmarkTransfer(b *testing.B) {
	// Pick the fixture sizes; each fixture is generated once, when a case first needs it.
	var scales []transferScale
	switch scale := os.Getenv("YATM_TRANSFER_BENCH_SCALE"); scale {
	case "":
		scales = []transferScale{{"large", 4, 1 << 30}, {"small", 100_000, 10 << 10}}
	case "small":
		scales = []transferScale{{"large", 4, 8 << 20}, {"small", 1_000, 10 << 10}}
	default:
		b.Fatalf("YATM_TRANSFER_BENCH_SCALE is empty or small, got %q", scale)
	}
	root := realDir(b, b.TempDir())
	sources := make(map[string]*transferSource, len(scales))

	// Discard the copy of each Job log line the runners write to stderr, hundreds of megabytes at full
	// size; every Job log keeps its lines, and a failed Job's log is printed.
	discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(b, err)
	stderr := os.Stderr
	os.Stderr = discard
	logrus.SetOutput(discard)
	b.Cleanup(func() {
		os.Stderr = stderr
		logrus.SetOutput(stderr)
		_ = discard.Close()
	})

	// Run the three stages of every Media kind, fixture and Compression choice in order.
	for _, media := range []string{"tar", "volume"} {
		for _, scale := range scales {
			for _, algorithm := range []string{"off", "zstd", "lz4"} {
				b.Run(media+"/"+scale.name+"/"+algorithm, func(b *testing.B) {
					if sources[scale.name] == nil {
						sources[scale.name] = generateTransferSource(b, root, scale)
					}
					group := newTransferGroup(b, media, sources[scale.name], algorithm)
					for _, stage := range []struct {
						name string
						run  func(*testing.B)
					}{{"archive", group.archive}, {"restore", group.restore}, {"scan", group.scan}} {
						if !b.Run(stage.name, stage.run) {
							return
						}
					}
				})
			}
		}
	}
}

// generateTransferSource writes the scale's files under root/<name>, a thousand to a directory. A file's
// content depends only on its name: 1 KiB blocks alternate between a seeded random stream and repeated
// text, so it compresses about 2:1.
func generateTransferSource(b *testing.B, root string, scale transferScale) *transferSource {
	b.Helper()

	// Write the files in parallel, hashing the bytes as they are written.
	names := make([]string, scale.count)
	for i := range names {
		names[i] = path.Join(scale.name, fmt.Sprintf("d%03d", i/1000), fmt.Sprintf("f%06d.bin", i))
	}
	order := make([]int, scale.count)
	for i := range order {
		order[i] = i
	}
	if os.Getenv("YATM_TRANSFER_BENCH_COLD") == "1" {
		// Files that came at different times lie anywhere on the disk, not in the order of their names.
		order = rand.New(rand.NewPCG(1, 2)).Perm(scale.count)
	}
	hashes := make([][32]byte, scale.count)
	forEachParallel(b, scale.count, func(position int) (err error) {
		i := order[position]
		hashes[i], err = writeTransferFile(filepath.Join(root, filepath.FromSlash(names[i])), names[i], scale.size)
		return err
	})

	// Originals are on the disk long before an Archive reads them. Left to the kernel, their writeback
	// would share the disk with whatever is timed when it starts.
	unix.Sync()

	// Key the hashes by name.
	source := &transferSource{transferScale: scale, root: root, hashes: make(map[string][32]byte, scale.count)}
	for i, name := range names {
		source.hashes[name] = hashes[i]
	}
	return source
}

func writeTransferFile(filename, name string, size int64) ([32]byte, error) {
	// Create the file and its directory.
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return [32]byte{}, fmt.Errorf("create fixture directory failed, %w", err)
	}
	file, err := os.Create(filename)
	if err != nil {
		return [32]byte{}, fmt.Errorf("create fixture file failed, %w", err)
	}

	// Write and hash the content in chunks of whole block pairs, seeded by the file's own name.
	random := rand.NewChaCha8(sha256.Sum256([]byte(name)))
	hash := sha256.New()
	chunk := make([]byte, min(size, 1<<20))
	for left := size; left > 0; {
		part := chunk[:min(left, int64(len(chunk)))]
		for offset := 0; offset < len(part); offset += len(transferText) {
			block := part[offset:min(offset+len(transferText), len(part))]
			if offset/len(transferText)%2 == 0 {
				_, _ = random.Read(block)
			} else {
				copy(block, transferText)
			}
		}
		hash.Write(part)
		if _, err := file.Write(part); err != nil {
			_ = file.Close()
			return [32]byte{}, fmt.Errorf("write fixture file failed, %w", err)
		}
		left -= int64(len(part))
	}
	if err := file.Close(); err != nil {
		return [32]byte{}, fmt.Errorf("close fixture file failed, %w", err)
	}
	return [32]byte(hash.Sum(nil)), nil
}

// newTransferGroup opens a Catalog and Executor as the service does, attaches the Media kind's stand-in
// device and serves the production services to the group's clients over an in-memory connection.
func newTransferGroup(b testing.TB, media string, source *transferSource, algorithm string) *transferGroup {
	b.Helper()
	ctx := b.Context()
	root := realDir(b, b.TempDir())
	g := &transferGroup{source: source, compression: settingspkg.BuiltinCompression(),
		restoreRoot: filepath.Join(root, "restore")}
	if algorithm != "off" {
		g.compression.Enabled, g.compression.Algorithm = proto.Bool(true), proto.String(algorithm)
	}

	// Open the Catalog and Settings; the Executor may read the fixture and write the restore directory.
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(root, "catalog.db"),
		func(*gorm.DB) error { return nil })
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, catalog.Close()) })
	appSettings := settingspkg.NewWithCatalog(catalog.Write, catalog.Read, settingspkg.PreviewDefinition{})
	g.settings = appSettings
	lib := library.NewWithCatalog(catalog.Write, catalog.Read, appSettings.LibraryReader)
	require.NoError(b, lib.AutoMigrate())
	require.NoError(b, appSettings.AutoMigrate())
	paths := executor.Paths{Work: filepath.Join(root, "work"),
		Access: []executor.AccessRange{{Root: source.root}, {Root: g.restoreRoot}}}
	require.NoError(b, lib.PrepareTemporary(paths.Work))
	require.NoError(b, os.Mkdir(g.restoreRoot, 0o755))

	// Attach the stand-in device: a Hard disk with a filesystem, or a Tape drive with an empty cartridge.
	var scripts executor.Scripts
	volumes := executortest.New(b)
	var discs []string
	if media == "disc" {
		g.device, scripts.Discs = filepath.Join(root, "disc.img"), transferDiscScripts(b, root)
		discs = []string{g.device}
	}
	if media == "volume" {
		g.device, _, g.volumeDir = volumes.Add(b, "ata-transfer-disk", false)
	}
	volumes.Configure(&scripts)
	g.exe = executor.NewWithCatalog(catalog.Write, catalog.Read, lib, appSettings, []string{transferTapeDevice}, discs,
		paths, scripts, nil)
	volumes.Use(g.exe)
	if media == "tar" {
		g.device, g.drive = transferTapeDevice, attachTransferDrive(b, g.exe)
	}
	require.NoError(b, g.exe.AutoMigrate())
	require.NoError(b, g.exe.ReconcileStorage(ctx))

	// Serve the production services in memory; the stages use only their clients.
	api := apis.New(lib, g.exe, appSettings)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(apis.UnaryServerInterceptor),
		grpc.ChainStreamInterceptor(apis.StreamServerInterceptor))
	entity.RegisterJobServiceServer(server, api)
	api.RegisterLocations(server)
	g.exe.RegisterJobServices(server)
	go func() { _ = server.Serve(listener) }()
	b.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///transfer", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(b, err)
	b.Cleanup(func() { _ = conn.Close() })
	g.jobs, g.media = entity.NewJobServiceClient(conn), entity.NewMediaServiceClient(conn)
	g.archives = entity.NewArchiveJobServiceClient(conn)
	g.restores, g.scans = entity.NewRestoreJobServiceClient(conn), entity.NewScanJobServiceClient(conn)

	// Register the fixture as the source Location and the empty directory as the restore Location.
	locations := entity.NewLocationServiceClient(conn)
	created, err := locations.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{
		Name: "Transfer", RootPath: source.root}})
	require.NoError(b, err)
	g.sourceID = created.Location.Id
	created, err = locations.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{
		Name: "Restore", RootPath: g.restoreRoot, RestoreTarget: true}})
	require.NoError(b, err)
	g.destination = created.Location.Id
	return g
}

// attachTransferDrive serves the Executor's Tape drive with a stand-in whose identification script
// reports its barcode and whose Encrypt script hands it the key, as the tapetest fixtures do. The
// cartridge's records are released when the group ends.
func attachTransferDrive(b testing.TB, exe *executor.Executor) *tapetest.Drive {
	b.Helper()
	dir := b.TempDir()
	drive := tapetest.NewDrive()
	drive.ScriptKey = filepath.Join(dir, "key")
	drive.Scripts = devicepkg.TapeScripts{
		ReadInfo: writeTransferScript(b, dir, "info", fmt.Sprintf(`printf '{"barcode":"%s"}' > "$OUT"`, drive.Barcode)),
		Encrypt:  writeTransferScript(b, dir, "encrypt", fmt.Sprintf(`cp "$KEY_FILE" %q`, drive.ScriptKey)),
	}
	exe.UseTapes(drive.Scripts, transferDrive{drive})
	b.Cleanup(func() { drive.Records = nil })
	return drive
}

// transferDiscScripts stands in for a Disc device whose disc is an image file, blank while empty. The
// burn keeps a copy of the staging directory under root and writes the listed files beside the image,
// which the mount script copies back for a read-back.
func transferDiscScripts(t testing.TB, root string) devicepkg.DiscScripts {
	t.Helper()
	dir := t.TempDir()
	return devicepkg.DiscScripts{
		Info: writeTransferScript(t, dir, "disc_info", `if [ -s "$DEVICE" ]; then
	uuid= label=
	while IFS='=' read -r key value; do
		case "$key" in UUID) uuid=$value ;; LABEL) label=$value ;; esac
	done < "$DEVICE"
	printf '{"identity":"%s","format":"iso9660","label":"%s","blank":false}\n' "$uuid" "$label" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":1073741824}\n' > "$OUT"
fi`),
		Burn: writeTransferScript(t, dir, "disc_burn", fmt.Sprintf(`root=%q
staging=$(dirname "$FILE_LIST")
printf '%%s\n' "$staging" > "$root/staging.path"
cp -a "$staging" "$root/staging"
tree="$DEVICE.tree"
mkdir "$tree"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$tree/$(dirname "$disc")"
	cp "$source" "$tree/$disc"
done < "$FILE_LIST"
printf 'UUID=%%s\nLABEL=%%s\n' "$MEDIA_IDENTITY" "$MEDIA_NAME" > "$DEVICE"`, root)),
		Mount:  writeTransferScript(t, dir, "disc_mount", `cp -Rp "$DEVICE.tree"/. "$MOUNT_POINT"/`),
		Umount: writeTransferScript(t, dir, "disc_umount", `rm -rf "$MOUNT_POINT"/*`),
	}
}

func writeTransferScript(b testing.TB, dir, name, body string) string {
	b.Helper()
	filename := filepath.Join(dir, name)
	require.NoError(b, os.WriteFile(filename, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755))
	return filename
}

// archive writes the fixture to the Media: a FORMAT of the Tape, or the first write to the Volume.
func (g *transferGroup) archive(b *testing.B) {
	// Prepare the Archive untimed, then time only its Media write.
	requireOneOperation(b)
	b.StopTimer()
	id := g.prepareArchive(b)
	g.cold(b, filepath.Join(g.source.root, g.source.name))
	g.measure(b, func() { g.writeMedia(b, id) })

	// Check what was written.
	g.checkArchive(b, id)
}

// ensureArchived archives the fixture untimed for a stage whose Archive did not run.
func (g *transferGroup) ensureArchived(b *testing.B) {
	if g.mediaID != 0 {
		return
	}
	id := g.prepareArchive(b)
	g.writeMedia(b, id)
	g.checkArchive(b, id)
}

// prepareArchive creates the Archive of the fixture directory and waits until it is ready for Media. It
// first removes the signature cache an earlier group's Archive wrote onto the originals, so every
// Archive reads and writes the same.
func (g *transferGroup) prepareArchive(b testing.TB) int64 {
	b.Helper()
	clearSignatureCache(b, filepath.Join(g.source.root, g.source.name))
	selection := &entity.FileSelection{Target: &entity.FileSelection_Location{
		Location: &entity.LocationSelection{LocationId: g.sourceID, Path: g.source.name}}}
	created, err := g.archives.Create(b.Context(), &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: []*entity.FileSelection{selection}}})
	require.NoError(b, err)
	g.waitJob(b, created.Job.Id, jobReady)
	return created.Job.Id
}

func (g *transferGroup) writeMedia(b testing.TB, id int64) {
	b.Helper()
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: g.device,
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Name: "Transfer", Compression: g.compression}
	if g.drive != nil {
		target.Kind, target.Mode = entity.MediaKind_MEDIA_KIND_TAPE, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT
		target.Identity, target.Profile = "ABC001", entity.NewTapeProfile(entity.TapeDefaultTarFormat(), "")
	}
	_, err := g.archives.WriteMedia(b.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
	require.NoError(b, err)
	g.waitJob(b, id, jobCompleted)
}

// checkArchive requires every fixture file submitted to one Media and recorded there healthy with its
// size and SHA-256: on the Volume as a file of its stored size carrying the signature cache, on the Tape
// within the records the drive holds.
func (g *transferGroup) checkArchive(b *testing.B, id int64) {
	b.Helper()

	// Every item is submitted to the same Media; remember where each fixture file went.
	g.archived = make(map[string]archivedFile, g.source.count)
	request := &entity.ListArchiveJobFilesRequest{Id: id, Limit: 1000}
	for {
		page, err := g.archives.ListFiles(b.Context(), request)
		require.NoError(b, err)
		for _, item := range page.Items {
			require.Equal(b, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status, item.File.TargetPath)
			require.NotNil(b, item.MediaId, item.File.TargetPath)
			start := strings.Index(item.File.TargetPath, "/"+g.source.name+"/") + 1
			require.Positive(b, start, item.File.TargetPath)
			if g.mediaID == 0 {
				g.mediaID, g.libraryDir = *item.MediaId, item.File.TargetPath[:start]+g.source.name
			}
			require.Equal(b, g.mediaID, *item.MediaId, item.File.TargetPath)
			g.archived[item.File.MediaPath] = archivedFile{
				name: item.File.TargetPath[start:], target: item.File.TargetPath}
		}
		if !page.HasMore {
			break
		}
		request.Cursor = page.Items[len(page.Items)-1].File.TargetPath
	}
	require.Len(b, g.archived, g.source.count)

	// Every copy is healthy with its source's size and SHA-256; a Volume file holds the stored bytes.
	var stored int64
	count := g.listPositions(b, func(position *entity.Position) {
		file, ok := g.archived[position.Path]
		require.True(b, ok, position.Path)
		want := g.source.hashes[file.name]
		require.Equal(b, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.Health, position.Path)
		require.Equal(b, g.source.size, position.SizeBytes, position.Path)
		require.Equal(b, want[:], position.Sha256, position.Path)
		size := position.SizeBytes
		if position.StoredSizeBytes != nil {
			size = *position.StoredSizeBytes
		}
		stored += size
		if g.volumeDir != "" {
			checkVolumeFile(b, filepath.Join(g.volumeDir, filepath.FromSlash(position.Path)), size)
		}
	})
	require.Equal(b, g.source.count, count)
	if g.compression.GetEnabled() {
		require.Less(b, stored, g.source.bytes()*3/4, "compression must shrink the fixture")
	}

	// The cartridge holds the stored bytes plus at most 4 KiB of tar framing per member and the padded
	// end of the Tape file.
	if g.drive != nil {
		var recorded int64
		for _, record := range g.drive.Records {
			recorded += int64(len(record.Data))
		}
		require.GreaterOrEqual(b, recorded, stored)
		framing := int64(g.source.count)<<12 + 2*int64(entity.TapeDefaultTarFormat().GetRecordBytes())
		require.LessOrEqual(b, recorded, stored+framing)
	}
}

// checkVolumeFile requires the Volume file to hold size bytes and carry the signature cache, read as
// its raw extended attribute.
func checkVolumeFile(b *testing.B, filename string, size int64) {
	b.Helper()
	info, err := os.Lstat(filename)
	require.NoError(b, err)
	require.Equal(b, size, info.Size(), filename)
	n, err := unix.Getxattr(filename, signatureAttribute(), nil)
	require.NoError(b, err, filename)
	require.Positive(b, n, filename)
}

// restore reads every archived file back from the Media into the empty restore Location.
func (g *transferGroup) restore(b *testing.B) {
	requireOneOperation(b)
	b.StopTimer()
	g.ensureArchived(b)
	ctx := b.Context()

	// Create the Restore of the fixture's Library directory and wait until it is ready for Media.
	dir, err := g.exe.Lib().GetByPath(ctx, library.Root.ID, g.libraryDir)
	require.NoError(b, err)
	require.NotNil(b, dir, g.libraryDir)
	created, err := g.restores.Create(ctx, &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		Destination: &entity.RestoreDestination{LocationId: g.destination},
		Selections: []*entity.FileSelection{{Scope: entity.FileScope_FILE_SCOPE_ALL,
			Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: dir.ID}}}},
	}})
	require.NoError(b, err)
	id := created.Job.Id
	g.waitJob(b, id, jobReady)

	// Read the Media.
	g.measure(b, func() {
		target := &entity.ReadMediaTarget{Kind: g.kind(), Device: g.device}
		_, err := g.restores.RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: id, Target: target})
		require.NoError(b, err)
		g.waitJob(b, id, jobCompleted)
	})

	// Every file is verified and equals its source, then the restored files are removed.
	progress, err := g.restores.GetProgress(ctx, &entity.GetRestoreJobProgressRequest{Id: id})
	require.NoError(b, err)
	require.EqualValues(b, g.source.count, progress.Summary.GetVerifiedFiles())
	require.Zero(b, progress.Summary.GetDamagedFiles()+progress.Summary.GetPendingFiles())
	files := make([]archivedFile, 0, len(g.archived))
	for _, file := range g.archived {
		files = append(files, file)
	}
	forEachParallel(b, len(files), func(i int) error {
		filename := filepath.Join(g.restoreRoot, filepath.FromSlash(files[i].target))
		if sum, err := hashFile(filename); err != nil || sum != g.source.hashes[files[i].name] {
			return fmt.Errorf("restored %s differs from its source, err=%v", filename, err)
		}
		return nil
	})
	require.NoError(b, os.RemoveAll(g.restoreRoot))
	require.NoError(b, os.Mkdir(g.restoreRoot, 0o755))
}

// scan reads every copy on the Media again with a Media Scan: a Tape is always read completely, and a
// Volume with FORCE_READ, which ignores its signature cache.
func (g *transferGroup) scan(b *testing.B) {
	requireOneOperation(b)
	b.StopTimer()
	g.ensureArchived(b)
	ctx := b.Context()

	// Create the Scan, which reads as soon as it holds the device, and wait for it to apply its result.
	spec := &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: g.kind(), Device: g.device}}
	if g.drive == nil {
		spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	var id int64
	g.measure(b, func() {
		created, err := g.scans.Create(ctx, &entity.CreateScanJobRequest{Spec: spec})
		require.NoError(b, err)
		id = created.Job.Id
		g.waitJob(b, id, jobCompleted)
	})

	// The Scan read and matched every copy, and every copy stays healthy.
	progress, err := g.scans.GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(b, err)
	require.Equal(b, g.mediaID, progress.MediaId)
	require.False(b, progress.Incomplete)
	require.EqualValues(b, g.source.count, progress.MatchedCount)
	require.EqualValues(b, g.source.count, progress.UnchangedCount)
	require.Zero(b, progress.AddedCount+progress.ChangedCount+progress.RemovedCount+progress.MovedCount+
		progress.DamagedCount+progress.MissingCount+progress.UnreadableCount+progress.UnreadCount)
	count := g.listPositions(b, func(position *entity.Position) {
		require.Equal(b, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.Health, position.Path)
	})
	require.Equal(b, g.source.count, count)
}

func (g *transferGroup) kind() entity.MediaKind {
	if g.drive != nil {
		return entity.MediaKind_MEDIA_KIND_TAPE
	}
	return entity.MediaKind_MEDIA_KIND_VOLUME
}

// cold drops the content of the files a stage reads from the page cache, when
// YATM_TRANSFER_BENCH_COLD=1 asks for reads from the disk.
func (g *transferGroup) cold(b *testing.B, root string) {
	b.Helper()
	if os.Getenv("YATM_TRANSFER_BENCH_COLD") != "1" {
		return
	}
	var files []string
	require.NoError(b, filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			files = append(files, filename)
		}
		return err
	}))
	forEachParallel(b, len(files), func(i int) error { return evictFile(files[i]) })
}

// measure times run and reports the process's CPU time as cpu-s/op and the fixture's bytes as MB/s.
func (g *transferGroup) measure(b *testing.B, run func()) {
	runtime.GC()
	before := cpuTime(b)
	b.StartTimer()
	run()
	b.StopTimer()
	b.ReportMetric((cpuTime(b) - before).Seconds(), "cpu-s/op")
	b.SetBytes(g.source.bytes())
}

// listPositions visits every copy on the group's Media, whatever its health, and returns their count.
func (g *transferGroup) listPositions(b *testing.B, visit func(*entity.Position)) int {
	b.Helper()
	request := &entity.ListMediaPositionsRequest{Id: g.mediaID, Limit: proto.Int64(1000)}
	for value := range entity.PositionHealth_name {
		if value != int32(entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED) {
			request.Health = append(request.Health, entity.PositionHealth(value))
		}
	}
	count := 0
	for {
		page, err := g.media.ListPositions(b.Context(), request)
		require.NoError(b, err)
		for _, position := range page.Positions {
			visit(position)
		}
		count += len(page.Positions)
		if !page.HasMore {
			return count
		}
		request.AfterPath = proto.String(page.Positions[len(page.Positions)-1].Path)
	}
}

func jobReady(job *entity.Job, _ bool) bool {
	return job.Status == entity.JobStatus_JOB_STATUS_READY && job.Phase == entity.JobPhase_JOB_PHASE_UNSPECIFIED
}

// jobCompleted also waits for the runner to stop, since a completed Job may still hold its device.
func jobCompleted(job *entity.Job, running bool) bool {
	return job.Status == entity.JobStatus_JOB_STATUS_COMPLETED && !running
}

// waitJob polls the Job until done, and fails with the Job log once its runner stops short of it.
func (g *transferGroup) waitJob(b testing.TB, id int64, done func(job *entity.Job, running bool) bool) {
	b.Helper()
	for {
		// Observe the runner first, so a stopped runner is judged by a status at least as new.
		running := g.exe.IsRunning(id)
		reply, err := g.jobs.Get(b.Context(), &entity.GetJobRequest{Id: id})
		require.NoError(b, err)
		if done(reply.Job, running) {
			return
		}
		if !running {
			b.Fatalf("job %d stopped at %s/%s: %s\n%s", id, reply.Job.Status, reply.Job.Phase, reply.Job.Error,
				g.jobLog(b, id))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (g *transferGroup) jobLog(b testing.TB, id int64) string {
	var text strings.Builder
	cursor := int64(0)
	for {
		page, err := g.jobs.ListLogLines(b.Context(), &entity.ListJobLogLinesRequest{Id: id, Cursor: &cursor,
			Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_NEWER})
		if err != nil {
			return text.String() + err.Error()
		}
		for _, line := range page.Lines {
			text.WriteString(line.Text)
			if line.Complete {
				text.WriteByte('\n')
			}
		}
		if !page.HasNewer || page.AfterCursor <= cursor {
			return text.String()
		}
		cursor = page.AfterCursor
	}
}

// requireOneOperation fails a run of more than one operation: each Job changes the Catalog, so another
// one would measure a different workload.
func requireOneOperation(b *testing.B) {
	if b.N != 1 {
		b.Fatalf("run with -benchtime=1x: each Job changes the Catalog, b.N=%d", b.N)
	}
}

// cpuTime is the user and system CPU time the process has used.
func cpuTime(b *testing.B) time.Duration {
	var usage unix.Rusage
	require.NoError(b, unix.Getrusage(unix.RUSAGE_SELF, &usage))
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// signatureAttribute is the extended attribute the engine keeps a file's signature cache in.
func signatureAttribute() string {
	if runtime.GOOS == "darwin" {
		return "acp.signature"
	}
	return "user.acp.signature"
}

func clearSignatureCache(b testing.TB, root string) {
	b.Helper()
	attribute := signatureAttribute()
	require.NoError(b, filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if _, err := unix.Getxattr(filename, attribute, nil); err != nil {
			return nil
		}
		return unix.Removexattr(filename, attribute)
	}))
}

func hashFile(filename string) ([32]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return [32]byte{}, err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return [32]byte{}, err
	}
	return [32]byte(hash.Sum(nil)), nil
}

// forEachParallel runs work for every index, one goroutine per CPU, and fails b on the first error.
func forEachParallel(b *testing.B, count int, work func(int) error) {
	b.Helper()
	var group errgroup.Group
	group.SetLimit(runtime.GOMAXPROCS(0))
	for i := range count {
		group.Go(func() error { return work(i) })
	}
	require.NoError(b, group.Wait())
}

// realDir resolves a temporary directory's symbolic links, as Location roots are recorded.
func realDir(b testing.TB, dir string) string {
	b.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(b, err)
	return resolved
}
