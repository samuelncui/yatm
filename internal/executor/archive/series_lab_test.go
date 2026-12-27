//go:build linux || darwin

package archive_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/compression"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// seriesLab runs real Jobs over Media series as the service does. Everything it needs lies below root, so
// another process, or another lab, continues where one stopped: the Catalog, the scratch directories,
// stand-in Hard disks and Discs, and the cartridges of the stand-in Tape drive once save wrote them.
type seriesLab struct {
	t    testing.TB
	root string
	exe  *executor.Executor
	lib  *library.Library
	db   *gorm.DB

	settings *settingspkg.Module

	jobs      entity.JobServiceClient
	archives  entity.ArchiveJobServiceClient
	restores  entity.RestoreJobServiceClient
	scans     entity.ScanJobServiceClient
	media     entity.MediaServiceClient
	locations entity.LocationServiceClient
	location  int64

	disks volumetest.Disks
	tapes map[string]*tapetest.Drive
	// ltfsDrive is the drive behind the LTFS cartridge loaded last.
	ltfsDrive *tapetest.Drive
	// onCommand sees each command of the Tape drive before it runs, and its answer when it returns a
	// function.
	onCommand func(barcode string, command tape.Command) func(*tape.Response, *error)
	rng       *rand.Rand
	jobCount  int
}

const (
	labTape  = "/dev/nst0"
	labDiscs = 6
	// labRecord is small, so that a Tape file has many records and little fill.
	labRecord = 4096
)

// openSeriesLab opens the lab at root, creating it when root is empty. Each change edits the configured
// paths before the service starts.
func openSeriesLab(t testing.TB, root string, changes ...func(*executor.Paths)) *seriesLab {
	t.Helper()
	l := &seriesLab{t: t, root: root, tapes: make(map[string]*tapetest.Drive), rng: rand.New(rand.NewPCG(7, 11))}
	for _, name := range []string{"originals", "scratch/data", "scratch/parity", "disks", "discs", "tapes", "ltfs", "scripts"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name), 0o755))
	}

	// Open the Catalog and the Settings as the server does.
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(root, "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	t.Cleanup(func() { _ = catalog.Close() })
	l.db = catalog.Write
	settings := settingspkg.NewWithCatalog(catalog.Write, catalog.Read, settingspkg.PreviewDefinition{})
	l.settings = settings
	l.lib = library.NewWithCatalog(catalog.Write, catalog.Read, settings.LibraryReader)
	require.NoError(t, l.lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	paths := executor.Paths{Work: filepath.Join(root, "work"), Access: []executor.AccessRange{{Root: root}},
		DataShardScratch: filepath.Join(root, "scratch/data"), ParityShardScratch: filepath.Join(root, "scratch/parity")}
	for _, change := range changes {
		change(&paths)
	}
	require.NoError(t, l.lib.PrepareTemporary(paths.Work))

	// Attach the stand-in devices: the disks of an earlier lab, and a row of Disc drives.
	volumes, err := volumetest.Install(filepath.Join(root, "disks"))
	require.NoError(t, err)
	scripts := executor.Scripts{Discs: transferDiscScriptsAt(t, filepath.Join(root, "scripts")), HardDisks: devicepkg.HardDiskScripts{
		Info: volumes.Info, Groups: []devicepkg.ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: volumes.Mount, Umount: volumes.Umount, Format: volumes.Format}},
	}}
	known, err := filepath.Glob(filepath.Join(root, "disks", "*.json"))
	require.NoError(t, err)
	for _, filename := range known {
		l.attachDisk(strings.TrimSuffix(filepath.Base(filename), ".json"))
	}
	var discs []string
	for number := range labDiscs {
		discs = append(discs, l.disc(number))
	}
	l.exe = executor.NewWithCatalog(catalog.Write, catalog.Read, l.lib, settings, []string{labTape}, discs, paths, scripts, nil)
	l.exe.UseDiskProvider(l)
	l.loadTapes()
	require.NoError(t, l.exe.AutoMigrate())
	require.NoError(t, l.exe.ReconcileStorage(t.Context()))

	// Small turns and little memory keep the buffers of a test small.
	execution := settingspkg.DefaultJobExecution()
	execution.DiskTurnMib, execution.BufferMemoryMib = 1, 32
	_, err = settings.Job.Save(t.Context(), &entity.JobSettings{Execution: execution})
	require.NoError(t, err)
	require.NoError(t, l.exe.ResumeSeries(t.Context()))

	// Serve the production services in memory.
	api := apis.New(l.lib, l.exe, settings)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(apis.UnaryServerInterceptor), grpc.ChainStreamInterceptor(apis.StreamServerInterceptor))
	entity.RegisterJobServiceServer(server, api)
	api.RegisterLocations(server)
	l.exe.RegisterJobServices(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///lab", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	l.jobs, l.media, l.archives = entity.NewJobServiceClient(conn), entity.NewMediaServiceClient(conn), entity.NewArchiveJobServiceClient(conn)

	l.restores, l.locations = entity.NewRestoreJobServiceClient(conn), entity.NewLocationServiceClient(conn)
	l.scans = entity.NewScanJobServiceClient(conn)

	// One Location holds the originals of every Job.
	locations, err := l.locations.List(t.Context(), &entity.ListLocationsRequest{})
	require.NoError(t, err)
	if len(locations.Locations) > 0 {
		l.location = locations.Locations[0].Id
	} else {
		created, err := l.locations.Create(t.Context(), &entity.CreateLocationRequest{
			Location: &entity.Location{Name: "Originals", RootPath: filepath.Join(root, "originals")}})
		require.NoError(t, err)
		l.location = created.Location.Id
	}
	entries, err := os.ReadDir(filepath.Join(root, "originals"))
	require.NoError(t, err)
	l.jobCount = len(entries)
	return l
}

// reopen continues the lab as a restarted service does, once its computations ended.
func (l *seriesLab) reopen(changes ...func(*executor.Paths)) *seriesLab {
	l.t.Helper()
	l.settle()
	l.save()
	return openSeriesLab(l.t, l.root, changes...)
}

// rewind returns a completed closing Job's bundle to the moment before its last write was recorded.
func (l *seriesLab) rewind(bundle string) error {
	db, err := resource.OpenSQLite(bundle)
	if err != nil {
		return err
	}
	defer resource.CloseDB(db)
	ready := entity.JobStatus_JOB_STATUS_READY
	return errors.Join(
		db.Exec("UPDATE items SET status = ?, media_id = NULL", entity.CopyStatus_COPY_STATUS_PENDING).Error,
		db.Exec("UPDATE job SET status = ?, checkpoint = ?", ready, ready).Error,
	)
}

// settle waits until every group that a sealed member completed has its parity shards and nothing
// computes any more.
func (l *seriesLab) settle() {
	l.t.Helper()
	open, err := l.lib.ListOpenSeries(l.t.Context())
	require.NoError(l.t, err)
	for _, series := range open {
		written := make(map[string]bool)
		shards, err := l.lib.ListParityShards(l.t.Context(), library.ParityShardFilter{SeriesID: series.ID})
		require.NoError(l.t, err)
		for _, shard := range shards {
			written[parity.ParityShard{Group: int(shard.GroupNumber), Index: shard.ShardIndex}.FileName()] = true
		}
		last, completed := library.LastDataMember(l.members(series.ID)), 0
		if last != nil {
			if completed = int(*last.SeriesNumber); !sealed(last) {
				completed--
			}
		}
		require.Eventually(l.t, func() bool {
			progress, err := l.exe.SeriesComputation(series.ID)
			if progress != nil && err == nil {
				return false
			}
			for group := 1; group <= completed; group++ {
				for index := 1; index <= series.Params().M; index++ {
					name := parity.ParityShard{Group: group, Index: index}.FileName()
					if _, err := os.Stat(filepath.Join(l.root, "scratch", "parity", fmt.Sprintf("series-%d", series.ID), name)); err != nil && !written[name] {
						return false
					}
				}
			}
			return true
		}, time.Minute, time.Millisecond)
	}
}

func (l *seriesLab) List(ctx context.Context) ([]disk.Disk, error) { return l.disks.List(ctx) }
func (l *seriesLab) Check(ctx context.Context, device string) (disk.Disk, error) {
	return l.disks.Check(ctx, device)
}
func (l *seriesLab) Signatures(ctx context.Context, device string) ([]disk.Signature, error) {
	return l.disks.Signatures(ctx, device)
}

func (l *seriesLab) attachDisk(name string) string {
	device := "/dev/disk/by-id/" + name
	l.disks = append(l.disks, disk.Disk{Device: device, CapacityBytes: 8 << 40, State: disk.Usable})
	return device
}

// blankDisk attaches a Hard disk without a filesystem.
func (l *seriesLab) blankDisk(name string) string {
	l.t.Helper()
	scripts := &volumetest.Scripts{Root: filepath.Join(l.root, "disks")}
	_, err := scripts.Add(name, volumetest.DiskFacts{Type: "HDD", SerialNumber: "SN-" + name, CapacityBytes: 8 << 40})
	require.NoError(l.t, err)
	return l.attachDisk(name)
}

func (l *seriesLab) disc(number int) string {
	return filepath.Join(l.root, "discs", fmt.Sprintf("disc%d.img", number))
}

// transferDiscScriptsAt are the scripts of a Disc whose device is an image file, blank while empty. A
// burn lays its files out in a tree beside the image; a file named corrupt beside it damages the data
// objects.
func transferDiscScriptsAt(t testing.TB, dir string) devicepkg.DiscScripts {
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
		Burn: writeTransferScript(t, dir, "disc_burn", `tree="$DEVICE.tree"
mkdir "$tree"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$tree/$(dirname "$disc")"
	cp "$source" "$tree/$disc"
done < "$FILE_LIST"
if [ -e "$DEVICE.corrupt" ]; then
	for file in "$tree"/.yatm/data/*; do printf 'damaged' | dd of="$file" bs=1 seek=700 conv=notrunc 2>/dev/null; done
fi
printf 'UUID=%s\nLABEL=%s\n' "$MEDIA_IDENTITY" "$MEDIA_NAME" > "$DEVICE"`),
		Mount:  writeTransferScript(t, dir, "disc_mount", `cp -Rp "$DEVICE.tree"/. "$MOUNT_POINT"/`),
		Umount: writeTransferScript(t, dir, "disc_umount", `find "$MOUNT_POINT" -mindepth 1 -delete`),
	}
}

// load puts the cartridge of a barcode in the Tape drive, a new one when the lab has none.
func (l *seriesLab) load(barcode string) *tapetest.Drive {
	l.t.Helper()
	drive := l.tapes[barcode]
	if drive == nil {
		drive = tapetest.NewDrive()
		drive.Barcode = barcode + "L5"
		l.tapes[barcode] = drive
	}
	dir := filepath.Join(l.root, "scripts", barcode)
	require.NoError(l.t, os.MkdirAll(dir, 0o755))
	drive.ScriptKey = filepath.Join(dir, "key")
	drive.Scripts = devicepkg.TapeScripts{
		ReadInfo: writeTransferScript(l.t, dir, "info", fmt.Sprintf(`printf '{"barcode":"%s"}' > "$OUT"`, drive.Barcode)),
		Encrypt:  writeTransferScript(l.t, dir, "encrypt", fmt.Sprintf(`cp "$KEY_FILE" %q`, drive.ScriptKey)),
	}
	l.exe.UseTapes(drive.Scripts, labDrive{Drive: drive, barcode: barcode, lab: l})
	return drive
}

// loadLTFS puts a cartridge in the drive whose LTFS filesystem is a directory below root. Its unmount
// captures an Index that lists every file in one extent.
func (l *seriesLab) loadLTFS(barcode string) {
	l.t.Helper()
	dir, cartridge := filepath.Join(l.root, "scripts", barcode), filepath.Join(l.root, "ltfs", barcode)
	require.NoError(l.t, os.MkdirAll(dir, 0o755))
	require.NoError(l.t, os.MkdirAll(cartridge, 0o755))
	l.ltfsDrive = tapetest.NewDrive()
	l.exe.UseTapes(devicepkg.TapeScripts{
		ReadInfo: writeTransferScript(l.t, dir, "info", fmt.Sprintf(`printf '{"barcode":"%s"}' > "$OUT"`, barcode)),
		Encrypt:  writeTransferScript(l.t, dir, "encrypt", ""),
		Mkfs:     writeTransferScript(l.t, dir, "mkfs", fmt.Sprintf(`find %q -mindepth 1 -delete`, cartridge)),
		Mount:    writeTransferScript(l.t, dir, "mount", fmt.Sprintf(`rmdir "$MOUNT_POINT"; ln -s %q "$MOUNT_POINT"`, cartridge)),
		Umount: writeTransferScript(l.t, dir, "umount", fmt.Sprintf(`emit() {
	echo "<directory><name>$2</name><contents>"
	ls -A "$1" | while read -r name; do
		if [ -d "$1/$name" ]; then
			(emit "$1/$name" "$name")
			continue
		fi
		size=$(($(wc -c < "$1/$name")))
		echo "<file><name>$name</name><length>$size</length><extentinfo><extent><fileoffset>0</fileoffset><partition>b</partition>"
		echo "<startblock>10</startblock><byteoffset>0</byteoffset><bytecount>$size</bytecount></extent></extentinfo></file>"
	done
	echo "</contents></directory>"
}
{ echo "<ltfsindex>"; emit %[1]q %[2]s; echo "</ltfsindex>"; } > "$TAPE_DIR/%[2]s.schema"
rm -f "$MOUNT_POINT"
mkdir -p "$MOUNT_POINT"`, cartridge, barcode)),
	}, l.ltfsDrive)
}

// labDrive lets the lab see the commands of the drive.
type labDrive struct {
	*tapetest.Drive
	barcode string
	lab     *seriesLab
}

func (d labDrive) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := d.Drive.Open(identity)
	if err != nil {
		return nil, err
	}
	limits := []byte{0, 0x20, 0, 0, 0, 0} // 2 MiB
	respond := func(ctx context.Context, command tape.Command) (tape.Response, error) {
		if command.CDB[0] == 0x05 {
			copy(command.Data, limits)
			return tape.Response{Completed: true, Residual: int32(len(command.Data) - len(limits))}, nil
		}
		var after func(*tape.Response, *error)
		if d.lab.onCommand != nil {
			after = d.lab.onCommand(d.barcode, command)
		}
		response, err := transport.Execute(ctx, command)
		if after != nil {
			after(&response, &err)
		}
		return response, err
	}
	return &tapetest.BoundedTransport{Limit: 2 << 20, Transport: &tapetest.ScriptedTransport{Transport: transport, Respond: respond}}, nil
}

func isWrite(command tape.Command) bool    { return command.CDB[0] == 0x0a }
func isFilemark(command tape.Command) bool { return command.CDB[0] == 0x10 && command.CDB[4] == 1 }

// save writes the cartridges below root, where the next lab finds them.
func (l *seriesLab) save() {
	for barcode, drive := range l.tapes {
		var content bytes.Buffer
		if err := gob.NewEncoder(&content).Encode(drive.Records); err != nil {
			panic(err)
		}
		if err := os.WriteFile(filepath.Join(l.root, "tapes", barcode), content.Bytes(), 0o600); err != nil {
			panic(err)
		}
	}
}

func (l *seriesLab) loadTapes() {
	l.t.Helper()
	entries, err := os.ReadDir(filepath.Join(l.root, "tapes"))
	require.NoError(l.t, err)
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(l.root, "tapes", entry.Name()))
		require.NoError(l.t, err)
		drive := l.load(entry.Name())
		require.NoError(l.t, gob.NewDecoder(bytes.NewReader(content)).Decode(&drive.Records))
	}
}

// series creates an open series with shards of shardSize bytes, which may be below what the API creates.
func (l *seriesLab) series(name string, k, m int, shardSize int64) *library.MediaSeries {
	l.t.Helper()
	series, err := l.lib.CreateSeries(l.t.Context(), &library.MediaSeries{Name: name, StoredParams: &entity.SeriesParams{K: uint32(k), M: uint32(m), ShardSizeBytes: shardSize,
		Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}})
	require.NoError(l.t, err)
	return series
}

// archive creates an Archive of new random originals with these sizes, in name order, and waits until it
// is ready for Media.
func (l *seriesLab) archive(sizes ...int) int64 {
	l.t.Helper()
	l.jobCount++
	name := fmt.Sprintf("job%03d", l.jobCount)
	require.NoError(l.t, os.Mkdir(l.original(name), 0o755))
	for index, size := range sizes {
		content := make([]byte, size)
		for i := range content {
			content[i] = byte(l.rng.Uint32())
		}
		require.NoError(l.t, os.WriteFile(l.original(name, fmt.Sprintf("file%03d", index)), content, 0o644))
	}
	created, err := l.archives.Create(l.t.Context(), &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{
		Selections: []*entity.FileSelection{{Target: &entity.FileSelection_Location{Location: &entity.LocationSelection{LocationId: l.location, Path: name}}}},
	}})
	require.NoError(l.t, err)
	l.ready(created.Job.Id)
	return created.Job.Id
}

func (l *seriesLab) original(elements ...string) string {
	return filepath.Join(append([]string{l.root, "originals"}, elements...)...)
}

func (l *seriesLab) ready(id int64) {
	l.t.Helper()
	job := l.wait(id)
	require.Equal(l.t, entity.JobStatus_JOB_STATUS_READY, job.Status, job.Error)
}

// wait waits until no attempt of the Job runs and returns the Job.
func (l *seriesLab) wait(id int64) *entity.Job {
	l.t.Helper()
	require.Eventually(l.t, func() bool { return !l.exe.IsRunning(id) }, time.Minute, time.Millisecond)
	reply, err := l.jobs.Get(l.t.Context(), &entity.GetJobRequest{Id: id})
	require.NoError(l.t, err)
	return reply.Job
}

func labCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(1), FrameSizeMib: proto.Uint32(1)}
}

// tapeTarget is a FORMAT of a tar Tape into a series, 0 for none.
func tapeTarget(barcode string, series int64) *entity.ArchiveMediaTarget {
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: labTape, Identity: barcode,
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: labCompression(),
		Profile: entity.NewTapeProfile(&entity.TarFormat{RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum(), RecordBytes: proto.Uint32(labRecord)}, "")}
	if series != 0 {
		target.SeriesId = &series
	}
	return target
}

func volumeSeriesTarget(device string, series int64) *entity.ArchiveMediaTarget {
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device,
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: labCompression()}
	if series != 0 {
		target.SeriesId = &series
	}
	return target
}

func discTarget(device string, series int64, readBack bool) *entity.ArchiveMediaTarget {
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device, ReadBack: &readBack,
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: labCompression()}
	if series != 0 {
		target.SeriesId = &series
	}
	return target
}

// ltfsTarget is a FORMAT of an LTFS Tape into a series, 0 for none.
func ltfsTarget(barcode string, series int64) *entity.ArchiveMediaTarget {
	target := tapeTarget(barcode, series)
	target.Profile = entity.NewTapeProfile(nil, "")
	return target
}

// appendTo is an APPEND to the Media that target formatted.
func appendTo(target *entity.ArchiveMediaTarget) *entity.ArchiveMediaTarget {
	target = proto.Clone(target).(*entity.ArchiveMediaTarget)
	target.Mode, target.SeriesId, target.Profile = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, nil, nil
	return target
}

// insert puts the cartridge of a Tape target in the drive; the other Media stay in their devices.
func (l *seriesLab) insert(target *entity.ArchiveMediaTarget) {
	l.t.Helper()
	switch _, err := os.Stat(filepath.Join(l.root, "ltfs", target.Identity)); {
	case target.Kind != entity.MediaKind_MEDIA_KIND_TAPE:
	case err == nil || target.Profile.GetTape().GetLtfs() != nil:
		l.loadLTFS(target.Identity)
	default:
		l.load(target.Identity)
	}
}

// start starts a Media write.
func (l *seriesLab) start(id int64, target *entity.ArchiveMediaTarget) {
	l.t.Helper()
	l.insert(target)
	_, err := l.archives.WriteMedia(l.t.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
	require.NoError(l.t, err)
}

// write runs a Media write to its end and returns the Job.
func (l *seriesLab) write(id int64, target *entity.ArchiveMediaTarget) *entity.Job {
	l.t.Helper()
	l.start(id, target)
	return l.wait(id)
}

// complete runs a Media write that must complete the Job.
func (l *seriesLab) complete(id int64, target *entity.ArchiveMediaTarget) {
	l.t.Helper()
	job := l.write(id, target)
	require.Equal(l.t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
}

func (l *seriesLab) progress(id int64) *entity.GetArchiveJobProgressResponse {
	l.t.Helper()
	reply, err := l.archives.GetProgress(l.t.Context(), &entity.GetArchiveJobProgressRequest{Id: id})
	require.NoError(l.t, err)
	return reply
}

func (l *seriesLab) items(id int64) []*entity.ArchiveItem {
	l.t.Helper()
	reply, err := l.archives.ListFiles(l.t.Context(), &entity.ListArchiveJobFilesRequest{Id: id, Limit: 1000})
	require.NoError(l.t, err)
	return reply.Items
}

// pending returns the base names of the Job's files that no Media holds yet.
func (l *seriesLab) pending(id int64) (names []string) {
	l.t.Helper()
	for _, item := range l.items(id) {
		if item.Status == entity.CopyStatus_COPY_STATUS_PENDING {
			names = append(names, path.Base(item.File.TargetPath))
		}
	}
	return names
}

func (l *seriesLab) log(id int64) string {
	l.t.Helper()
	content, err := os.ReadFile(filepath.Join(l.root, "work", "jobs", fmt.Sprint(id), "job.log"))
	require.NoError(l.t, err)
	return string(content)
}

func (l *seriesLab) members(series int64) []*library.Media {
	l.t.Helper()
	members, err := l.lib.ListSeriesMembers(l.t.Context(), series)
	require.NoError(l.t, err)
	return members
}

func (l *seriesLab) last(series int64) *library.Media {
	l.t.Helper()
	members := l.members(series)
	require.NotEmpty(l.t, members)
	return members[len(members)-1]
}

func sealed(member *library.Media) bool {
	return member.Profile.Series.WriteState == entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED
}

// object returns the bytes of a member's object as the Media holds it.
func (l *seriesLab) object(member *library.Media, place *entity.SeriesPlace) []byte {
	l.t.Helper()
	if member.Profile.GetTape().GetTar() != nil {
		return l.tapeFile(member.Identity, place.GetTapeFile())
	}
	content, err := os.ReadFile(filepath.Join(l.mediaRoot(member), filepath.FromSlash(place.GetPath())))
	require.NoError(l.t, err)
	return content
}

// mediaRoot returns the directory that holds the files of a Volume, a Disc or an LTFS Tape.
func (l *seriesLab) mediaRoot(member *library.Media) string {
	l.t.Helper()
	if member.Kind == entity.MediaKind_MEDIA_KIND_TAPE {
		return filepath.Join(l.root, "ltfs", member.Identity)
	}
	pattern, root := filepath.Join(l.root, "disks", "*.json"), func(filename string) string {
		return filepath.Join(strings.TrimSuffix(filename, ".json"), "data")
	}
	if member.Kind == entity.MediaKind_MEDIA_KIND_DISC {
		pattern, root = filepath.Join(l.root, "discs", "*.img"), func(filename string) string { return filename + ".tree" }
	}
	filenames, err := filepath.Glob(pattern)
	require.NoError(l.t, err)
	for _, filename := range filenames {
		content, err := os.ReadFile(filename)
		require.NoError(l.t, err)
		if strings.Contains(string(content), member.Identity) {
			return root(filename)
		}
	}
	l.t.Fatalf("no stand-in medium has the identity %s", member.Identity)
	return ""
}

// tapeFile returns the records of one Tape file of a cartridge.
func (l *seriesLab) tapeFile(barcode string, file uint64) (content []byte) {
	l.t.Helper()
	for _, record := range l.tapes[barcode].Records {
		switch {
		case record.Mark && file == 0:
			return content
		case record.Mark:
			file--
		case file == 0:
			content = append(content, record.Data...)
		}
	}
	return content
}

// area returns a member's data area as its Media holds it.
func (l *seriesLab) area(member *library.Media) (area []byte) {
	l.t.Helper()
	for _, object := range member.Profile.Series.DataObjects {
		content := l.object(member, object.Place)
		require.EqualValues(l.t, object.LengthBytes, len(content), "member %d object %v", *member.SeriesNumber, object.Place)
		area = append(area, content...)
	}
	return area
}

// packed returns the files of an object by base name, as the public tools extract them.
func packed(t testing.TB, object []byte) map[string][]byte {
	t.Helper()
	files, reader := make(map[string][]byte), tar.NewReader(compression.NewStreamReader(bytes.NewReader(object)))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		require.NoError(t, err)
		if header.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(reader)
			require.NoError(t, err)
			files[path.Base(header.Name)] = content
		}
	}
}

// verify checks that the Library, the scratch directories and the Media of a series agree: every parity
// shard, on Media or local, equals the parity computed at once from the data areas on Media, every local
// data shard equals its part of the data area, every copy holds its recorded content, and each group
// that sealing completed still has what its members need. It returns the parity groups with every
// parity shard on Media.
func (l *seriesLab) verify(seriesID int64) (protected int) {
	l.t.Helper()
	l.settle()
	ctx := l.t.Context()
	series, err := l.lib.GetSeries(ctx, seriesID)
	require.NoError(l.t, err)
	params := series.Params()
	areas, last := make(map[int][]byte), 0
	members := l.members(seriesID)
	for index, member := range members {
		require.EqualValues(l.t, index+1, *member.SeriesNumber)
		if !member.Profile.Series.Closing {
			last = index + 1
			areas[last] = l.area(member)
			l.verifyCopies(member, areas[last])
		}
	}
	shard := func(shard parity.DataShard) []byte {
		area := areas[shard.Member]
		from := min(int64(shard.Index-1)*params.ShardSize, int64(len(area)))
		return area[from:min(from+params.ShardSize, int64(len(area)))]
	}
	coder, err := parity.NewCoder(params.K, params.M)
	require.NoError(l.t, err)

	// Collect the parity shards on Media, each as its object holds it.
	records, err := l.lib.ListParityShards(ctx, library.ParityShardFilter{SeriesID: seriesID})
	require.NoError(l.t, err)
	byID := make(map[int64]*library.Media)
	for _, member := range members {
		byID[member.ID] = member
	}
	onMedia := make(map[parity.ParityShard][]byte)
	for _, record := range records {
		content := packed(l.t, l.object(byID[record.MediaID], record.Place))
		sum := sha256.Sum256(content["payload"])
		require.Equal(l.t, record.SHA256, sum[:])
		require.Contains(l.t, string(content["header.json"]), hex.EncodeToString(sum[:]))
		onMedia[parity.ParityShard{Group: int(record.GroupNumber), Index: record.ShardIndex}] = content["payload"]
	}

	// Compare each group with the parity of the data areas as they are on Media.
	scratch := func(kind, name string) string {
		return filepath.Join(l.root, "scratch", kind, fmt.Sprintf("series-%d", seriesID), name)
	}
	completed := last
	if last > 0 && !sealed(members[last-1]) {
		completed--
	}
	for group := 1; group <= last+params.K-1; group++ {
		data, length := make([][]byte, params.K), 0
		for position, source := range params.GroupData(group) {
			if source.Member > 0 {
				data[position] = shard(source)
				length = max(length, len(data[position]))
			}
		}
		want := make([][]byte, params.M)
		for index := range want {
			want[index] = make([]byte, length)
		}
		require.NoError(l.t, coder.Encode(data, want))
		held, computed := 0, 0
		for index := 1; index <= params.M; index++ {
			name := parity.ParityShard{Group: group, Index: index}
			content, ok := onMedia[name]
			if ok {
				held++
			} else if file, err := parity.OpenParityFile(filepath.Dir(scratch("parity", name.FileName())), name); err == nil {
				content, err = io.ReadAll(io.NewSectionReader(file, 0, file.Size()))
				require.NoError(l.t, errors.Join(err, file.Close()))
			} else {
				require.ErrorIs(l.t, err, fs.ErrNotExist)
				continue
			}
			computed++
			require.True(l.t, bytes.Equal(want[index-1], content), "parity shard %d of group %d differs", index, group)
		}
		if held == params.M {
			protected++
		}

		// Until its parity shards exist, a group keeps its data shards.
		if computed == params.M {
			continue
		}
		require.Greater(l.t, group, completed, "group %d of a sealed member is computed", group)
		for _, source := range params.GroupData(group) {
			if source.Member > 0 && len(shard(source)) > 0 {
				require.FileExists(l.t, scratch("data", source.FileName()))
			}
		}
	}

	// Every local data shard is the recorded part of its data area, once the next write to the last member has
	// cut what a crash left behind it, and none belongs to an unknown member.
	entries, err := os.ReadDir(filepath.Dir(scratch("data", "any")))
	if !errors.Is(err, fs.ErrNotExist) {
		require.NoError(l.t, err)
	}
	for _, entry := range entries {
		var name parity.DataShard
		_, err := fmt.Sscanf(entry.Name(), "data-%d-%d", &name.Member, &name.Index)
		require.NoError(l.t, err)
		require.LessOrEqual(l.t, name.Member, last, "%s belongs to no member", entry.Name())
		file, err := parity.OpenDataFile(filepath.Dir(scratch("data", "any")), name, false)
		require.NoError(l.t, err)
		if name.Member == last && !sealed(members[last-1]) {
			require.NoError(l.t, file.Truncate(int64(len(shard(name)))))
		}
		content, err := io.ReadAll(io.NewSectionReader(file, 0, file.Size()))
		require.NoError(l.t, errors.Join(err, file.Close()))
		require.True(l.t, bytes.Equal(shard(name), content), "local %s differs from the Media", entry.Name())
	}
	return protected
}

// verifyCopies checks every copy of a member at its place in the data area. The copies follow one another.
func (l *seriesLab) verifyCopies(member *library.Media, area []byte) {
	l.t.Helper()
	positions, err := l.lib.ListMediaFilePositions(l.t.Context(), member.ID, "", 1000)
	require.NoError(l.t, err)
	taken := make(map[int64]int64)
	for _, position := range positions {
		start, ok := member.Profile.Series.DataAreaOffset(position.StorageMetadata.GetTar())
		require.True(l.t, ok, position.Path)
		require.LessOrEqual(l.t, start+*position.StoredSize, int64(len(area)), position.Path)
		for other, end := range taken {
			require.True(l.t, start+*position.StoredSize <= other || end <= start, "copies of member %d overlap", *member.SeriesNumber)
		}
		taken[start] = start + *position.StoredSize
		hash, err := entity.SignatureSHA256(position.Signature)
		require.NoError(l.t, err)
		content, ok := packed(l.t, area[start:start+*position.StoredSize])[path.Base(position.Path)]
		require.True(l.t, ok, position.Path)
		sum := sha256.Sum256(content)
		require.Equal(l.t, hash, sum[:], position.Path)
	}
}
