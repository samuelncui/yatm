//go:build linux || darwin

package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const (
	seriesTapeDevice = "/dev/nst0"
	seriesDiscs      = 3
)

// The kinds a series member is written on.
const (
	onTape   = entity.MediaKind_MEDIA_KIND_TAPE
	onVolume = entity.MediaKind_MEDIA_KIND_VOLUME
	onDisc   = entity.MediaKind_MEDIA_KIND_DISC
)

// seriesFixture is a Media series that the Media layer writes as an Archive has it written, on Media
// stand-ins that Restore Jobs then read.
type seriesFixture struct {
	t       *testing.T
	exe     *executor.Executor
	lib     *library.Library
	db      *gorm.DB
	series  *library.MediaSeries
	params  parity.Params
	volumes *executortest.Volumes
	discs   []string
	rng     *rand.Rand
	// open gives the Executor of a new process over the same databases and directories.
	open func() *executor.Executor

	// writer is a Job whose attempt holds the series while members are written.
	writer int64
	hold   *executor.SeriesHold
	stop   func()

	dataScratch, parityScratch string
	members                    []*seriesMember
	content                    map[string][]byte
}

// seriesMember is one member on its Media.
type seriesMember struct {
	kind   entity.MediaKind
	device string
	drive  *tapetest.Drive
	media  *library.Media
}

func newSeriesFixture(t *testing.T, k, m int, shardSize int64) *seriesFixture {
	t.Helper()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &seriesFixture{t: t, rng: rand.New(rand.NewPCG(uint64(k), uint64(m))), content: make(map[string][]byte), volumes: executortest.New(t),
		dataScratch: filepath.Join(root, "data-shards"), parityScratch: filepath.Join(root, "parity-shards")}
	for i := range seriesDiscs {
		f.discs = append(f.discs, filepath.Join(root, fmt.Sprintf("disc-%d.img", i)))
		require.NoError(t, os.WriteFile(f.discs[i], nil, 0o600))
	}

	// Open the Catalog, the Settings and an Executor with both scratch directories over all devices.
	mainDB, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	f.db, err = resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, f.db)
	f.lib = library.NewWithSettings(f.db, settings.LibraryReader)
	require.NoError(t, f.lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	require.NoError(t, os.Mkdir(f.dataScratch, 0o700))
	require.NoError(t, os.Mkdir(f.parityScratch, 0o700))
	execution := settingspkg.DefaultJobExecution()
	execution.FlushIntervalMs, execution.DiskTurnMib, execution.BufferMemoryMib = 100, 1, 32
	_, err = settings.Job.Save(ctx, &entity.JobSettings{Execution: execution})
	require.NoError(t, err)
	scripts := executor.Scripts{Discs: seriesDiscScripts(t)}
	f.volumes.Configure(&scripts)
	target := filepath.Join(root, "target")
	require.NoError(t, os.Mkdir(target, 0o755))
	discs := slices.Clone(f.discs)
	f.open = func() *executor.Executor {
		exe := executor.NewWithCatalog(mainDB, mainDB, f.lib, settings, []string{seriesTapeDevice}, discs,
			executor.Paths{Work: filepath.Join(root, "work"), Target: target, Access: []executor.AccessRange{{Root: target}},
				DataShardScratch: f.dataScratch, ParityShardScratch: f.parityScratch}, scripts, nil)
		f.volumes.Use(exe)
		require.NoError(t, exe.AutoMigrate())
		return exe
	}
	f.exe = f.open()
	require.NoError(t, f.lib.CreateLocation(ctx, &library.Location{ID: 1, Name: "Restore", ExecutorID: "local", RootPath: target, RestoreTarget: true}))
	f.series, err = f.lib.CreateSeries(ctx, &library.MediaSeries{Name: "test", StoredParams: &entity.SeriesParams{K: uint32(k), M: uint32(m), ShardSizeBytes: shardSize,
		Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}})
	require.NoError(t, err)
	f.params = f.series.Params()

	// Any Job that can run holds the series; this one never reads its own file.
	_, file := createMediaFile(t, f.lib, newTapeMedia("WRITER"), "", "writer.txt", []byte("writer"), nil)
	f.writer = createRestoreJob(t, f.exe, file.ID).ID
	waitIndexed(t, f.exe, f.writer)
	t.Cleanup(func() {
		if f.stop != nil {
			f.stop()
		}
		require.NoError(t, f.exe.RemoveSeriesScratch(ctx, f.series.ID))
	})
	return f
}

// begin runs an attempt that holds the series until idle.
func (f *seriesFixture) begin() {
	f.t.Helper()
	if f.stop != nil {
		return
	}
	started, stop := make(chan struct{}), make(chan struct{})
	require.NoError(f.t, f.exe.StartJob(context.Background(), f.writer, entity.JobKind_JOB_KIND_RESTORE, func(context.Context, executor.Runner) error {
		close(started)
		<-stop
		return nil
	}))
	<-started
	f.stop = sync.OnceFunc(func() {
		close(stop)
		require.Eventually(f.t, func() bool { return !f.exe.IsRunning(f.writer) }, 10*time.Second, time.Millisecond)
	})
	var err error
	f.hold, err = f.exe.HoldSeries(context.Background(), f.writer, f.series.ID)
	require.NoError(f.t, err)
}

// idle ends the writing Job and waits for every parity shard that can be computed.
func (f *seriesFixture) idle() {
	f.t.Helper()
	if f.stop != nil {
		last := f.members[len(f.members)-1].media.Profile.Series
		if last.WriteState == entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED && !last.Closing {
			require.NoError(f.t, f.hold.Wait(context.Background(), len(f.members), nil))
		}
		f.stop()
		f.stop = nil
	}
}

// file is one file of a member write; a voided one fails while it is read, after bytes of its content.
type file struct {
	path string
	data []byte
	void bool
}

func (f *seriesFixture) random(length int) []byte {
	value := make([]byte, length)
	for i := range value {
		value[i] = byte(f.rng.Uint32())
	}
	return value
}

// files returns files of random content under the next member's directory.
func (f *seriesFixture) files(lengths ...int) []file {
	var files []file
	for index, length := range lengths {
		files = append(files, file{path: fmt.Sprintf("%02d/%02d", len(f.members)+1, index), data: f.random(length)})
	}
	return files
}

// member writes files to the next member of the series.
func (f *seriesFixture) member(kind entity.MediaKind, files ...file) *seriesMember {
	f.t.Helper()
	f.begin()
	number, shards, err := f.hold.NextMember(context.Background())
	require.NoError(f.t, err)
	require.Equal(f.t, len(f.members)+1, number)
	return f.write(&seriesMember{kind: kind}, number, 1, shards, false, files)
}

// append writes files to the last member.
func (f *seriesFixture) append(files ...file) {
	f.t.Helper()
	f.begin()
	last := f.members[len(f.members)-1]
	f.write(last, len(f.members), uint64(len(last.media.Profile.Series.DataObjects))+1, nil, false, files)
}

// close closes the series with closing Media of a kind.
func (f *seriesFixture) close(kind entity.MediaKind) {
	f.t.Helper()
	f.begin()
	media, err := f.hold.StartClosing(context.Background())
	require.NoError(f.t, err)
	for _, shards := range media {
		f.write(&seriesMember{kind: kind}, len(f.members)+1, 1, shards, true, nil)
	}
	require.NoError(f.t, f.hold.Close(context.Background()))
	f.stop()
	f.stop = nil
}

func (f *seriesFixture) write(member *seriesMember, number int, write uint64, shards []parity.ParityShard, closing bool, files []file) *seriesMember {
	t, ctx := f.t, context.Background()
	t.Helper()
	target := &entity.ArchiveMediaTarget{Kind: member.kind, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
	if member.media == nil {
		target.Mode = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT
		f.insert(member, number)
	} else if member.kind == onTape {
		target.Identity = member.media.Identity
	}
	target.Device = member.device
	switch {
	case member.kind == onTape && member.media == nil:
		target.Identity = fmt.Sprintf("SER%03d", number)
		target.Profile = entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, 4096), "")
	case member.kind == onVolume:
		target.ScriptGroup = "ext4"
	case member.kind == onDisc:
		target.ReadBack = proto.Bool(false)
	}

	// The parity area comes from the scratch directory.
	var accepted []byte
	var local []*executor.LocalParityShard
	series := &mediapkg.SeriesWrite{Write: write, DataBytes: int64(f.params.K) * f.params.ShardSize, Accepted: func(p []byte) error {
		accepted = append(accepted, p...)
		return nil
	}}
	if member.media == nil {
		series.Header = &entity.SeriesMediaHeader{Series: f.series.ToEntity(), SeriesNumber: int64(number), Closing: closing, WrittenAtNs: 1}
		for _, shard := range shards {
			require.NoError(t, f.hold.Wait(ctx, shard.Group, nil))
			opened, err := f.hold.OpenParityShard(ctx, shard, closing)
			require.NoError(t, err)
			local = append(local, opened)
			series.Parity = append(series.Parity, mediapkg.ParityShardWrite{Header: opened.Header, Payload: io.NewSectionReader(opened, 0, opened.Size()),
				Files: func(context.Context, func([]byte) error) error { return nil }})
		}
	} else {
		series.DataBytes -= member.media.Profile.Series.DataAreaBytes()
	}
	series.Register = func(ctx context.Context, media *mediapkg.Descriptor, places []*entity.SeriesPlace) (*mediapkg.Descriptor, error) {
		var records []*library.ParityShard
		for index, shard := range local {
			shard.Record.Place = places[index]
			records = append(records, shard.Record)
			if err := shard.Close(); err != nil {
				return nil, err
			}
		}
		profile, seriesNumber := proto.Clone(media.Profile).(*entity.MediaProfile), int64(number)
		profile.Series = &entity.SeriesMemberProfile{Closing: closing}
		registered, err := f.hold.RegisterMember(ctx, &library.Media{Kind: media.Kind, Identity: media.Identity, Name: media.Name,
			Profile: profile, SeriesID: &f.series.ID, SeriesNumber: &seriesNumber}, records)
		if err != nil {
			return nil, err
		}
		member.media = registered
		return &mediapkg.Descriptor{ID: registered.ID, Kind: registered.Kind, Identity: registered.Identity, Name: registered.Name, Profile: registered.Profile}, nil
	}

	// Write the files one after another.
	attempt, backends := f.attempt(member)
	defer attempt.Leases.Release()
	attempt.Series = series
	backend, err := backends.ForWrite(ctx, attempt, target)
	require.NoError(t, err)
	session, err := backend.OpenWrite(ctx, attempt, target)
	require.NoError(t, err)
	targets := make(map[string]mediapkg.TargetRef)
	for _, file := range files {
		ref, err := session.Target(file.path, int64(len(file.data)))
		require.NoError(t, err)
		writer, err := ref.Content.Open(ctx, transfer.ContentMetadata{Info: resultInfo{name: filepath.Base(file.path), size: int64(len(file.data))}})
		require.NoError(t, err)
		if file.void {
			_, err = writeContent(writer, file.data[:len(file.data)/2])
			require.NoError(t, err)
			require.ErrorIs(t, writer.Finish(nil, fmt.Errorf("the original shrank, %w", transfer.ErrSourceRead)), transfer.ErrMemberSettled)
			continue
		}
		_, err = writeContent(writer, file.data)
		require.NoError(t, err)
		sum := sha256.Sum256(file.data)
		require.NoError(t, writer.Finish(sum[:], nil))
		targets[file.path] = ref
	}
	result, err := session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, result.Stop)
	if !slices.Contains(f.members, member) {
		f.members = append(f.members, member)
	}
	if closing {
		return member
	}

	// Keep the local copy, record the data object and publish the files.
	area, err := f.hold.OpenDataArea(ctx, member.media.ID)
	require.NoError(t, err)
	require.NoError(t, area.Append(accepted[:result.DataObject.LengthBytes]))
	member.media, err = area.Record(ctx, result.DataObject.Place, false)
	require.NoError(t, err)
	require.NoError(t, area.Close())
	_, err = f.lib.CommitMedia(ctx, member.media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		for _, path := range slices.Sorted(maps.Keys(targets)) {
			staged, stored := targets[path].Position()
			storage, err := result.FinalizeStorage(staged, stored)
			if err != nil {
				return err
			}
			index := slices.IndexFunc(files, func(file file) bool { return file.path == path })
			sum := sha256.Sum256(files[index].data)
			f.content[path] = files[index].data
			if err := yield(&library.MediaFile{Path: path, Size: int64(len(files[index].data)), Mode: 0o600, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0),
				Hash: sum[:], StoredSize: stored, StorageMetadata: storage.Metadata}); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	var ids []int64
	for _, position := range f.positions(member) {
		ids = append(ids, position.ID)
	}
	_, err = f.lib.ImportArchivePositions(ctx, ids)
	require.NoError(t, err)
	member.media, err = f.lib.GetMedia(ctx, member.media.ID)
	require.NoError(t, err)
	return member
}

// insert gives a new member its blank Media.
func (f *seriesFixture) insert(member *seriesMember, number int) {
	f.t.Helper()
	switch member.kind {
	case onTape:
		drive := tapetest.NewDrive()
		drive.Barcode = fmt.Sprintf("SER%03dL5", number)
		directory := f.t.TempDir()
		drive.ScriptKey = filepath.Join(directory, "key")
		drive.Scripts = devicepkg.TapeScripts{
			ReadInfo: writeSeriesScript(f.t, directory, "info", fmt.Sprintf(`printf '{"barcode":"%s"}' > "$OUT"`, drive.Barcode)),
			Encrypt:  writeSeriesScript(f.t, directory, "encrypt", fmt.Sprintf(`cp "$KEY_FILE" %q`, drive.ScriptKey)),
		}
		member.drive, member.device = drive, seriesTapeDevice
	case onVolume:
		member.device = f.volumes.AddBlank(f.t, fmt.Sprintf("member-%d", number))
	case onDisc:
		require.NotEmpty(f.t, f.discs, "the fixture has no Disc device left")
		member.device, f.discs = f.discs[0], f.discs[1:]
	}
}

// attempt returns the Backends over a member's device and the values a write takes from its attempt.
func (f *seriesFixture) attempt(member *seriesMember) (*mediapkg.Attempt, *mediapkg.Backends) {
	f.t.Helper()
	queue, work := f.exe.Queue(), f.exe.Paths().Work
	backends := &mediapkg.Backends{}
	switch member.kind {
	case onTape:
		backends.Tapes = devicepkg.NewTapes(queue, []string{member.device}, member.drive.Scripts, work)
		backends.Tapes.UseProvider(member.drive)
	case onVolume:
		var scripts executor.Scripts
		f.volumes.Configure(&scripts)
		backends.Disks = devicepkg.NewHardDisks(queue, scripts.HardDisks, work)
		backends.Disks.UseProvider(f.volumes)
	case onDisc:
		backends.Discs = devicepkg.NewDiscs(queue, []string{member.device}, seriesDiscScripts(f.t), work)
	}
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return &mediapkg.Attempt{
		JobID: f.writer, Leases: queue.NewLeases(), Logger: logger, Work: work, Compression: &mediapkg.Compression{},
		Media: func(ctx context.Context, identity string) (*mediapkg.Descriptor, error) {
			stored, err := f.lib.GetMediaByIdentity(ctx, member.kind, identity)
			if err != nil || stored == nil {
				return nil, err
			}
			return &mediapkg.Descriptor{ID: stored.ID, Kind: stored.Kind, Identity: stored.Identity, Name: stored.Name, Profile: stored.Profile}, nil
		},
		Recorded: func(ctx context.Context, mediaID int64) func(string) (mediapkg.PathEntry, error) {
			recorded := f.lib.MediaPaths(ctx, mediaID)
			return func(path string) (mediapkg.PathEntry, error) {
				exists, directory, err := recorded(path)
				return mediapkg.PathEntry{Exists: exists, Directory: directory}, err
			}
		},
		TapeDir: func(context.Context, string) (string, error) { return f.t.TempDir(), nil },
		TapeSettings: func(context.Context, string) (*mediapkg.TapeSettings, error) {
			return &mediapkg.TapeSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL}, nil
		},
	}, backends
}

// positions returns the copies on a member in path order.
func (f *seriesFixture) positions(member *seriesMember) []*library.Position {
	f.t.Helper()
	positions, err := f.lib.ListMediaFilePositions(context.Background(), member.media.ID, "", 1000)
	require.NoError(f.t, err)
	return positions
}

// position returns the copy of a file.
func (f *seriesFixture) position(path string) *library.Position {
	f.t.Helper()
	for _, member := range f.members {
		for _, position := range f.positions(member) {
			if position.Path == path {
				return position
			}
		}
	}
	require.Fail(f.t, "no member holds "+path)
	return nil
}

// flip damages the byte at offset of the object at place on a member's Media.
func (f *seriesFixture) flip(member *seriesMember, place *entity.SeriesPlace, offset int64) {
	f.t.Helper()
	if member.kind != onTape {
		directory := member.device + ".tree"
		if member.kind == onVolume {
			directory = filepath.Join(f.volumes.Scripts.Root, filepath.Base(member.device), "data")
		}
		file, err := os.OpenFile(filepath.Join(directory, place.GetPath()), os.O_RDWR, 0)
		require.NoError(f.t, err)
		defer file.Close()
		value := make([]byte, 1)
		_, err = file.ReadAt(value, offset)
		require.NoError(f.t, err)
		value[0] ^= 0x5a
		_, err = file.WriteAt(value, offset)
		require.NoError(f.t, err)
		return
	}
	left := int64(place.OffsetBytes) + offset
	for _, record := range member.drive.Records {
		if left < int64(len(record.Data)) {
			record.Data[left] ^= 0x5a
			return
		}
		left -= int64(len(record.Data))
	}
	require.Fail(f.t, "the Tape ends before the byte")
}

// damage flips a byte in the middle of the frames of a file's copy.
func (f *seriesFixture) damage(path string) {
	f.t.Helper()
	position := f.position(path)
	member := f.holder(position.MediaID)
	locator := position.StorageMetadata.GetTar()
	for _, object := range member.media.Profile.Series.DataObjects {
		if locator.ObjectPath == object.Place.GetPath() && locator.TapeFile == object.Place.GetTapeFile() {
			f.flip(member, object.Place, int64(locator.OffsetBytes-object.Place.OffsetBytes)+*position.StoredSize/2)
			return
		}
	}
	require.Fail(f.t, "no data object holds "+path)
}

func (f *seriesFixture) holder(mediaID int64) *seriesMember {
	f.t.Helper()
	index := slices.IndexFunc(f.members, func(member *seriesMember) bool { return member.media.ID == mediaID })
	require.GreaterOrEqual(f.t, index, 0)
	return f.members[index]
}

// mark records the health of a file's copy.
func (f *seriesFixture) mark(health entity.PositionHealth, paths ...string) {
	f.t.Helper()
	for _, path := range paths {
		require.NoError(f.t, f.lib.PublishPositionHealth(context.Background(), &library.PositionHealthObservation{
			PositionID: f.position(path).ID, Health: health, CheckedAtNS: 1}))
	}
}

// lose marks members lost, by series number.
func (f *seriesFixture) lose(numbers ...int) {
	f.t.Helper()
	for _, number := range numbers {
		require.NoError(f.t, f.lib.MarkMediaLost(context.Background(), f.members[number-1].media.ID))
	}
}

// deleteMembers deletes members, by series number, as a user does who selects every member of the series.
func (f *seriesFixture) deleteMembers(numbers ...int) {
	f.t.Helper()
	require.NoError(f.t, f.exe.RemoveSeriesScratch(context.Background(), f.series.ID))
	var ids []int64
	for _, number := range numbers {
		ids = append(ids, f.members[number-1].media.ID)
	}
	deleted, err := f.lib.DeleteMedia(context.Background(), false, ids...)
	require.NoError(f.t, err)
	require.EqualValues(f.t, len(numbers), deleted.Media)
}

// heal makes every member and shard healthy again in the Library.
func (f *seriesFixture) heal() {
	f.t.Helper()
	healthy := map[string]any{"health_status": entity.PositionHealth_POSITION_HEALTH_HEALTHY}
	require.NoError(f.t, f.db.Model(&library.Position{}).Where("1 = 1").Updates(healthy).Error)
	require.NoError(f.t, f.db.Model(&library.ParityShard{}).Where("1 = 1").Updates(healthy).Error)
	for _, member := range f.members {
		require.NoError(f.t, f.db.Model(&library.Media{}).Where("id = ?", member.media.ID).Update("profile", member.media.Profile).Error)
	}
}

// paths returns the files of members, by series number.
func (f *seriesFixture) paths(numbers ...int) []string {
	f.t.Helper()
	var paths []string
	for _, number := range numbers {
		for _, position := range f.positions(f.members[number-1]) {
			paths = append(paths, position.Path)
		}
	}
	return paths
}

// seriesRestore is a Restore Job over files of the series.
type seriesRestore struct {
	*seriesFixture
	id     int64
	runner *jobRestoreRunner
	paths  []string
	output string
	loads  []int // the members loaded, by series number
}

// restore creates a Restore Job of files and waits for its preparation.
func (f *seriesFixture) restore(allowDamaged bool, paths ...string) *seriesRestore {
	f.t.Helper()
	ctx := context.Background()
	f.idle()
	var versions []int64
	for _, path := range paths {
		media := f.holder(f.position(path).MediaID).media
		file, err := f.lib.GetByPath(ctx, library.Root.ID, "Unforged/"+media.Identity+"/"+path)
		require.NoError(f.t, err)
		found, _, err := f.lib.ListFileVersions(ctx, file.ID, 0, 100)
		require.NoError(f.t, err)
		versions = append(versions, found[0].ID)
	}
	directory := fmt.Sprintf("job-%d", time.Now().UnixNano())
	reply, err := (&service{exe: f.exe}).Create(ctx, &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		FileVersionIds: versions, AllowDamagedCopies: allowDamaged, Destination: &entity.RestoreDestination{LocationId: 1, Path: directory}}})
	require.NoError(f.t, err)
	r := &seriesRestore{seriesFixture: f, id: reply.Job.Id, paths: paths, output: filepath.Join(f.exe.Paths().Target, directory)}
	r.settled()
	r.attach()
	f.t.Cleanup(func() { _ = r.runner.Close() })
	return r
}

func (r *seriesRestore) attach() {
	r.t.Helper()
	value, err := r.exe.GetJobRunner(context.Background(), r.id)
	require.NoError(r.t, err)
	r.runner = value.(*jobRestoreRunner)
}

// restart ends the process and starts a new one.
func (r *seriesRestore) restart() {
	r.t.Helper()
	require.NoError(r.t, r.runner.Close())
	r.exe = r.open()
	r.attach()
}

// settled waits for the running attempt and returns the Job.
func (r *seriesRestore) settled() *executor.Job {
	r.t.Helper()
	require.Eventually(r.t, func() bool { return !r.exe.IsRunning(r.id) }, 60*time.Second, time.Millisecond)
	job, err := r.exe.GetJob(context.Background(), r.id)
	require.NoError(r.t, err)
	return job
}

// media returns the Media the Job lists, or only the pending ones.
func (r *seriesRestore) media(pending bool) []*entity.RestoreMedia {
	r.t.Helper()
	request := &entity.ListRestoreJobMediaRequest{Id: r.id}
	if pending {
		request.FilterStatus = []entity.CopyStatus{entity.CopyStatus_COPY_STATUS_PENDING}
	}
	reply, err := (&service{exe: r.exe}).ListMedia(context.Background(), request)
	require.NoError(r.t, err)
	return reply.Media
}

// needs returns the series numbers of the pending Media.
func (r *seriesRestore) needs() []int {
	r.t.Helper()
	var numbers []int
	for _, media := range r.media(true) {
		numbers = append(numbers, slices.Index(r.members, r.holder(media.MediaId))+1)
	}
	slices.Sort(numbers)
	return numbers
}

// start begins the Media operation of a member.
func (r *seriesRestore) start(number int) {
	r.t.Helper()
	member := r.members[number-1]
	if member.kind == onTape {
		r.exe.UseTapes(member.drive.Scripts, member.drive)
	}
	r.loads = append(r.loads, number)
	_, err := (&service{exe: r.exe}).RestoreMedia(context.Background(), &entity.RestoreMediaRequest{Id: r.id,
		Target: &entity.ReadMediaTarget{Kind: member.kind, Device: member.device}})
	require.NoError(r.t, err)
}

// load runs the Media operation of a member to its end.
func (r *seriesRestore) load(number int) *executor.Job {
	r.t.Helper()
	r.start(number)
	return r.settled()
}

// finish loads pending Media until the Job completes, each without an error.
func (r *seriesRestore) finish() {
	r.t.Helper()
	for {
		needs := r.needs()
		if len(needs) == 0 {
			break
		}
		job := r.load(needs[0])
		require.Empty(r.t, job.Error)
	}
	job := r.settled()
	require.Equal(r.t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
}

// items returns the Job's items by path.
func (r *seriesRestore) items() map[string]*entity.RestoreItem {
	r.t.Helper()
	reply, err := (&service{exe: r.exe}).ListFiles(context.Background(), &entity.ListRestoreJobFilesRequest{Id: r.id, Limit: 1000})
	require.NoError(r.t, err)
	items := make(map[string]*entity.RestoreItem)
	for _, item := range reply.Items {
		items[item.Candidate.MediaPath] = item
	}
	return items
}

func (r *seriesRestore) summary() *entity.RestoreSummary {
	r.t.Helper()
	reply, err := (&service{exe: r.exe}).GetProgress(context.Background(), &entity.GetRestoreJobProgressRequest{Id: r.id})
	require.NoError(r.t, err)
	return reply.Summary
}

// restored returns the output of a file.
func (r *seriesRestore) restored(path string) ([]byte, error) {
	position := r.position(path)
	return os.ReadFile(filepath.Join(r.output, "Unforged", r.holder(position.MediaID).media.Identity, path))
}

// check requires the outputs of files to be their content, and no intermediate result to be left.
func (r *seriesRestore) check(paths ...string) {
	r.t.Helper()
	for _, path := range paths {
		got, err := r.restored(path)
		require.NoError(r.t, err)
		require.True(r.t, bytes.Equal(r.content[path], got), "the output of %s differs", path)
	}
	require.Empty(r.t, r.results())
}

// results returns the names of the Job's intermediate results.
func (r *seriesRestore) results() []string {
	r.t.Helper()
	entries, err := os.ReadDir(filepath.Join(r.parityScratch, fmt.Sprintf("restore-%d", r.id)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(r.t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// seriesDiscScripts stands in for Disc devices whose discs are image files, blank while empty; the burn
// copies the listed files beside the image and the mount copies them back.
func seriesDiscScripts(t *testing.T) devicepkg.DiscScripts {
	t.Helper()
	directory := t.TempDir()
	return devicepkg.DiscScripts{
		Info: writeSeriesScript(t, directory, "info", `if [ -s "$DEVICE" ]; then
	printf '{"identity":"%s","format":"iso9660","label":"one","blank":false}' "$(cat "$DEVICE")" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":1073741824}' > "$OUT"
fi`),
		Burn: writeSeriesScript(t, directory, "burn", `mkdir "$DEVICE.tree"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$DEVICE.tree/$(dirname "$disc")"
	cp "$source" "$DEVICE.tree/$disc"
done < "$FILE_LIST"
printf '%s' "$MEDIA_IDENTITY" > "$DEVICE"`),
		Mount:  writeSeriesScript(t, directory, "mount", `cp -Rp "$DEVICE.tree"/. "$MOUNT_POINT"/`),
		Umount: writeSeriesScript(t, directory, "umount", `rm -rf "$MOUNT_POINT"; mkdir -p "$MOUNT_POINT"`),
	}
}

func writeSeriesScript(t *testing.T, directory, name, body string) string {
	t.Helper()
	filename := filepath.Join(directory, name)
	require.NoError(t, os.WriteFile(filename, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755))
	return filename
}

// writeContent gives a content writer bytes that stay unchanged, in parts as the engine does, and returns
// how many it took.
func writeContent(w transfer.ContentWriter, p []byte) (taken int, err error) {
	for part := range slices.Chunk(p, 64<<10) {
		if err := w.WriteOwned(part, func() {}); err != nil {
			return taken, err
		}
		taken += len(part)
	}
	return taken, nil
}
