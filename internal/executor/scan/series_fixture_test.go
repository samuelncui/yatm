package scan

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const (
	memberShardSize = 1 << 20
	memberRecord    = 8 << 10
	memberDisk      = "member"
)

// memberMtime is the modification time of the files a test writes to a member.
var memberMtime = time.Unix(1_700_000_000, 123_456_789)

// memberFixture is an Executor with one device whose medium the tests write as a Media series member through
// the Media layer, and record with the Library's methods, without an Archive.
type memberFixture struct {
	exe      *executor.Executor
	db       *gorm.DB // the Library's
	kind     entity.MediaKind
	device   string
	drive    *memberDrive
	backends *mediapkg.Backends
	queue    *devicepkg.Queue
	// root holds the files of a Volume or a Disc.
	root string
	// key is the Tape's key after a write.
	key string
}

// memberDrive counts the READs of each record of the stand-in drive, calls the function in before ahead of one
// and fails the ones in faults.
type memberDrive struct {
	*tapetest.Drive
	reads  map[int]int
	before map[int]func()
	faults map[int]func() (tape.Response, error)
}

func (d *memberDrive) Open(identity tape.Identity) (tape.Transport, error) {
	transport, err := d.Drive.Open(identity)
	if err != nil {
		return nil, err
	}
	return &tapetest.BoundedTransport{Limit: 2 << 20, Transport: &tapetest.ScriptedTransport{Transport: transport,
		Respond: func(ctx context.Context, command tape.Command) (tape.Response, error) {
			if command.CDB[0] == 8 {
				d.reads[d.Cursor]++
				if before := d.before[d.Cursor]; before != nil {
					before()
				}
				if fault := d.faults[d.Cursor]; fault != nil {
					return fault()
				}
			}
			return transport.Execute(ctx, command)
		}}}, nil
}

// mediumError is a READ that meets an unrecovered error on the Tape.
func mediumError() (tape.Response, error) {
	sense := tapetest.Sense(3, 0, 0, 0)
	sense[12] = 0x11
	return tape.Response{Completed: true, Status: 2, Residual: memberRecord, Sense: sense}, nil
}

var memberKinds = []entity.MediaKind{entity.MediaKind_MEDIA_KIND_TAPE, entity.MediaKind_MEDIA_KIND_VOLUME, entity.MediaKind_MEDIA_KIND_DISC}

func forMemberKinds(t *testing.T, test func(t *testing.T, f *memberFixture)) {
	for _, kind := range memberKinds {
		t.Run(kind.String(), func(t *testing.T) { test(t, newMemberFixture(t, kind)) })
	}
}

func newMemberFixture(t *testing.T, kind entity.MediaKind) *memberFixture {
	t.Helper()
	// Sessions make their mount points in the temporary directory; keep them inside the test's own.
	t.Setenv("TMPDIR", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	db, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, libraryDB)
	lib := library.NewWithSettings(libraryDB, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())

	// Every kind has its stand-in; the fixture's medium is in one of them.
	volumes, disc := executortest.New(t), filepath.Join(root, "disc.img")
	var scripts executor.Scripts
	volumes.Configure(&scripts)
	scripts.Discs = memberDiscScripts(t, root)
	require.NoError(t, os.WriteFile(disc, nil, 0o600))
	work := filepath.Join(root, "work")
	exe := executor.NewWithCatalog(db, db, lib, settings, []string{"/dev/nst0"}, []string{disc}, executor.Paths{Work: work}, scripts, nil)
	require.NoError(t, exe.AutoMigrate())
	f := &memberFixture{exe: exe, db: libraryDB, kind: kind, queue: devicepkg.NewQueue()}
	f.drive = &memberDrive{Drive: tapetest.NewDrive(), reads: map[int]int{}, before: map[int]func(){}, faults: map[int]func() (tape.Response, error){}}
	f.drive.ScriptKey = filepath.Join(root, "key")
	f.drive.Scripts = devicepkg.TapeScripts{
		ReadInfo: writeMemberScript(t, root, "readinfo", `printf '{"barcode":"ABC001"}' > "$OUT"`),
		Encrypt:  writeMemberScript(t, root, "encrypt", fmt.Sprintf(`cp "$KEY_FILE" %q`, f.drive.ScriptKey)),
	}
	switch kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		f.device = "/dev/nst0"
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		f.device, f.root = volumes.AddBlank(t, memberDisk), filepath.Join(volumes.Scripts.Root, memberDisk, "data")
	case entity.MediaKind_MEDIA_KIND_DISC:
		f.device, f.root = disc, disc+".tree"
	}
	exe.UseTapes(f.drive.Scripts, f.drive)
	volumes.Use(exe)

	// The writes use devices of their own over the same stand-ins, because no Job holds them.
	f.backends = &mediapkg.Backends{
		Tapes: devicepkg.NewTapes(f.queue, []string{"/dev/nst0"}, f.drive.Scripts, work),
		Discs: devicepkg.NewDiscs(f.queue, []string{disc}, scripts.Discs, work),
		Disks: devicepkg.NewHardDisks(f.queue, scripts.HardDisks, work),
	}
	f.backends.Tapes.UseProvider(f.drive)
	f.backends.Disks.UseProvider(volumes)
	return f
}

func writeMemberScript(t *testing.T, directory, name, body string) string {
	t.Helper()
	filename := filepath.Join(directory, name)
	require.NoError(t, os.WriteFile(filename, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755))
	return filename
}

// memberDiscScripts burns the listed files into a tree beside the image, which holds the Disc's identity and
// is blank while empty.
func memberDiscScripts(t *testing.T, directory string) devicepkg.DiscScripts {
	return devicepkg.DiscScripts{
		Info: writeMemberScript(t, directory, "disc_info", `if [ -s "$DEVICE" ]; then
	printf '{"identity":"%s","format":"iso9660","label":"one","blank":false}' "$(cat "$DEVICE")" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":1073741824}' > "$OUT"
fi`),
		Burn: writeMemberScript(t, directory, "disc_burn", `mkdir "$DEVICE.tree"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$DEVICE.tree/$(dirname "$disc")"
	cp "$source" "$DEVICE.tree/$disc"
done < "$FILE_LIST"
printf '%s' "$MEDIA_IDENTITY" > "$DEVICE"`),
		Mount:  writeMemberScript(t, directory, "disc_mount", `rmdir "$MOUNT_POINT"; ln -s "$DEVICE.tree" "$MOUNT_POINT"`),
		Umount: writeMemberScript(t, directory, "disc_umount", `rm -rf "$MOUNT_POINT"; mkdir -p "$MOUNT_POINT"`),
	}
}

// memberFile is a file written to a member.
type memberFile struct {
	name  string
	data  []byte
	mtime time.Time
}

func (f memberFile) Name() string       { return path.Base(f.name) }
func (f memberFile) Size() int64        { return int64(len(f.data)) }
func (f memberFile) Mode() fs.FileMode  { return 0o640 }
func (f memberFile) ModTime() time.Time { return f.mtime }
func (f memberFile) IsDir() bool        { return false }
func (f memberFile) Sys() any           { return nil }

// memberSpec is the member a test writes: the last of a series that carries parity shards, one of each index.
type memberSpec struct {
	parity  int
	closing bool
	files   []memberFile
	// header changes the Media header before it is written, and record what the Library records of the shards.
	header func(*entity.SeriesMediaHeader)
	record func([]*library.ParityShard)
	// unrecorded leaves the member, and its series, out of the Library.
	unrecorded bool
}

// writtenMember is a member on the fixture's medium and what the Library records of it, nil without a record.
type writtenMember struct {
	media      *library.Media
	series     *library.MediaSeries
	parity     []*library.ParityShard
	places     []*entity.SeriesPlace
	object     *entity.SeriesDataObject
	storage    map[string]*entity.StorageMetadata
	storedSize map[string]int64
}

func memberContent(seed uint64, size int) []byte {
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8), 1}).Read(content)
	return content
}

// writeMember formats the medium as a member of a new series.
func (f *memberFixture) writeMember(t *testing.T, spec memberSpec) *writtenMember {
	t.Helper()
	ctx, lib, number := t.Context(), f.exe.Lib(), int64(spec.parity+1)
	member := &writtenMember{series: &library.MediaSeries{ID: 77, Name: "photos", StoredParams: &entity.SeriesParams{K: 2, M: uint32(max(spec.parity, 1)), ShardSizeBytes: memberShardSize,
		Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}, CreatedAtNS: 1}}
	earlier := make([]*library.Media, number)
	if !spec.unrecorded {
		// The members before it are only records: the Scan never loads them.
		member.series.ID = 0
		_, err := lib.CreateSeries(ctx, member.series)
		require.NoError(t, err)
		for before := int64(1); before < number; before++ {
			profile := entity.NewVolumeProfile("", false)
			profile.Series = &entity.SeriesMemberProfile{}
			registered, err := lib.RegisterSeriesMember(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("0000-%04d", before),
				Name: "earlier", Profile: profile, SeriesID: &member.series.ID, SeriesNumber: &before}, nil)
			require.NoError(t, err)
			earlier[before], err = lib.SealSeriesMember(ctx, registered.ID)
			require.NoError(t, err)
		}
	}

	// Parity shard r belongs to group number-r, in ascending group order, and stands in for real parity.
	var writes []mediapkg.ParityShardWrite
	for group := int64(1); group < number; group++ {
		payload := memberContent(uint64(1000+group), 300_000+int(group)*1000)
		sum := sha256.Sum256(payload)
		shard := &library.ParityShard{GroupNumber: group, ShardIndex: int(number - group), PayloadBytes: int64(len(payload)), SHA256: sum[:],
			DataShards: &entity.ParityGroupData{DataShards: []*entity.GroupDataShard{{MediaId: 1, SeriesNumber: group, Index: 2, ValidLengthBytes: int64(len(payload)), Coefficient: 7}}}}
		if earlier[group] != nil {
			shard.DataShards.DataShards[0].MediaId = earlier[group].ID
		}
		member.parity = append(member.parity, shard)
		lines := memberFileList(uint64(group))
		writes = append(writes, mediapkg.ParityShardWrite{Payload: bytes.NewReader(payload),
			Header: &entity.ParityShardHeader{Series: member.series.ToEntity(), Group: group, Index: uint32(shard.ShardIndex), PayloadBytes: shard.PayloadBytes,
				PayloadSha256: hex.EncodeToString(sum[:]), DataShards: []*entity.ParityShardSource{{SeriesNumber: group, MediaKind: entity.MediaKind_MEDIA_KIND_VOLUME,
					MediaIdentity: fmt.Sprintf("0000-%04d", group), Index: 2, ValidLengthBytes: shard.PayloadBytes, Coefficient: 7}}},
			Files: func(_ context.Context, yield func([]byte) error) error {
				for _, line := range lines {
					if err := yield(line); err != nil {
						return err
					}
				}
				return nil
			}})
	}
	header := &entity.SeriesMediaHeader{Series: member.series.ToEntity(), SeriesNumber: number, Closing: spec.closing, WrittenAtNs: memberMtime.UnixNano()}
	if spec.header != nil {
		spec.header(header)
	}

	// Record the member when its parity area is safe, as an Archive does.
	leases := f.queue.NewLeases()
	defer leases.Release()
	attempt := &mediapkg.Attempt{
		JobID: 1, Leases: leases, Logger: quietLogger(), Work: t.TempDir(), Compression: &mediapkg.Compression{},
		Media: func(context.Context, string) (*mediapkg.Descriptor, error) { return nil, nil },
		Recorded: func(context.Context, int64) func(string) (mediapkg.PathEntry, error) {
			return func(string) (mediapkg.PathEntry, error) { return mediapkg.PathEntry{}, nil }
		},
		TapeDir: func(context.Context, string) (string, error) { return t.TempDir(), nil },
		TapeSettings: func(context.Context, string) (*mediapkg.TapeSettings, error) {
			return &mediapkg.TapeSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL}, nil
		},
		Series: &mediapkg.SeriesWrite{Header: header, Parity: writes, Write: 1, DataBytes: 2 * memberShardSize, Accepted: func([]byte) error { return nil }},
	}
	attempt.Series.Register = func(ctx context.Context, media *mediapkg.Descriptor, places []*entity.SeriesPlace) (*mediapkg.Descriptor, error) {
		profile := proto.Clone(media.Profile).(*entity.MediaProfile)
		profile.Series = &entity.SeriesMemberProfile{Closing: spec.closing}
		f.key, member.places = profile.GetTape().GetEncryptionKey(), places
		registered := *media
		registered.ID, registered.Profile = 1, profile
		if spec.unrecorded {
			return &registered, nil
		}
		for i, place := range places {
			member.parity[i].Place = place
		}
		if spec.record != nil {
			spec.record(member.parity)
		}
		var err error
		member.media, err = lib.RegisterSeriesMember(ctx, &library.Media{Kind: media.Kind, Identity: media.Identity, Name: media.Name, Profile: profile,
			SeriesID: &member.series.ID, SeriesNumber: &number}, member.parity)
		if err != nil {
			return nil, err
		}
		registered.ID, registered.Profile = member.media.ID, member.media.Profile
		return &registered, nil
	}
	target := &entity.ArchiveMediaTarget{Kind: f.kind, Device: f.device, Name: "one", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT}
	switch f.kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		target.Identity, target.Profile = "ABC001", entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, memberRecord), "")
	case entity.MediaKind_MEDIA_KIND_DISC:
		target.ReadBack = proto.Bool(false)
	}
	backend, err := f.backends.ForWrite(ctx, attempt, target)
	require.NoError(t, err)
	session, err := backend.OpenWrite(ctx, attempt, target)
	require.NoError(t, err)

	// Write the files as the transfer engine does, then record what the medium kept.
	targets := make([]mediapkg.TargetRef, len(spec.files))
	for i, file := range spec.files {
		targets[i], err = session.Target(file.name, file.Size())
		require.NoError(t, err)
		writer, err := targets[i].Content.Open(ctx, transfer.ContentMetadata{Info: file})
		require.NoError(t, err)
		_, err = writeContent(writer, file.data)
		require.NoError(t, err)
		sum := sha256.Sum256(file.data)
		require.NoError(t, writer.Finish(sum[:], nil))
	}
	result, err := session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, result.Stop)
	member.object, member.storage, member.storedSize = result.DataObject, map[string]*entity.StorageMetadata{}, map[string]int64{}
	var recorded []*library.MediaFile
	for i, file := range spec.files {
		staged, stored := targets[i].Position()
		storage, err := result.FinalizeStorage(staged, stored)
		require.NoError(t, err)
		require.NotNil(t, storage)
		sum := sha256.Sum256(file.data)
		member.storage[file.name], member.storedSize[file.name] = storage.Metadata, *stored
		recorded = append(recorded, &library.MediaFile{Path: file.name, Size: file.Size(), StoredSize: stored, Mode: file.Mode(), ModTime: file.mtime,
			WriteTime: file.mtime, Hash: sum[:], StorageMetadata: storage.Metadata})
	}
	if spec.unrecorded || len(spec.files) == 0 {
		return member
	}
	member.media, err = lib.RecordSeriesDataObject(ctx, member.media.ID, result.DataObject, true)
	require.NoError(t, err)
	commitScanPositions(t, f.exe, member.media, recorded...)
	return member
}

// memberFileList is a file list that takes about 200 KB in its object, so that damage near the end hits it.
func memberFileList(seed uint64) (lines [][]byte) {
	content := []byte(hex.EncodeToString(memberContent(seed, 200_000)))
	for ; len(content) > 1000; content = content[1000:] {
		lines = append(lines, content[:1000])
	}
	return lines
}

func quietLogger() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

// tapeFile returns the index of the first record of a Tape file and its number of records.
func (f *memberFixture) tapeFile(number uint64) (first, count int) {
	for index, record := range f.drive.Records {
		switch {
		case record.Mark && number == 0:
			return first, index - first
		case record.Mark:
			first, number = index+1, number-1
		}
	}
	panic("the Tape has no such file")
}

// flip changes one byte of the object at place, counted from its end when offset is negative.
func (f *memberFixture) flip(t *testing.T, place *entity.SeriesPlace, offset int) {
	t.Helper()
	if f.root == "" {
		first, count := f.tapeFile(place.GetTapeFile())
		if offset < 0 {
			offset += count * memberRecord
		}
		f.drive.Records[first+offset/memberRecord].Data[offset%memberRecord] ^= 0x55
		return
	}
	filename := filepath.Join(f.root, place.GetPath())
	content, err := os.ReadFile(filename)
	require.NoError(t, err)
	if offset < 0 {
		offset += len(content)
	}
	content[offset] ^= 0x55
	require.NoError(t, os.WriteFile(filename, content, 0o600))
}

// remove takes the object at place off a medium with files.
func (f *memberFixture) remove(t *testing.T, place string) {
	t.Helper()
	require.NoError(t, os.Remove(filepath.Join(f.root, place)))
}

// digest is the SHA-256 of everything on the medium.
func (f *memberFixture) digest(t *testing.T) string {
	t.Helper()
	hash := sha256.New()
	for _, record := range f.drive.Records {
		fmt.Fprintln(hash, record.Mark, len(record.Data))
		hash.Write(record.Data)
	}
	if f.root != "" {
		require.NoError(t, filepath.WalkDir(f.root, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			content, err := os.ReadFile(name)
			fmt.Fprintln(hash, name, len(content))
			hash.Write(content)
			return err
		}))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// memberScan is a finished Media Scan of the fixture's medium.
type memberScan struct {
	id       int64
	job      *executor.Job
	progress *entity.GetScanJobProgressResponse
	log      string
}

// scan runs a Media Scan, giving a Tape without a record its key.
func (f *memberFixture) scan(t *testing.T, policy entity.ScanSignaturePolicy, status entity.JobStatus) memberScan {
	t.Helper()
	target := &entity.ReadMediaTarget{Kind: f.kind, Device: f.device}
	if f.kind == entity.MediaKind_MEDIA_KIND_TAPE {
		target.Profile = entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, memberRecord), f.key)
	}
	service := &service{exe: f.exe}
	created, err := service.Create(t.Context(), &entity.CreateScanJobRequest{Spec: &entity.ScanJobSpec{Target: target, SignaturePolicy: policy}})
	require.NoError(t, err)
	scan := memberScan{id: created.Job.Id}
	scan.job = waitScanStatus(t, f.exe, scan.id, status)
	scan.progress, err = service.GetProgress(t.Context(), &entity.GetScanJobProgressRequest{Id: scan.id})
	require.NoError(t, err)
	reader, err := f.exe.NewLogReader(t.Context(), scan.id)
	require.NoError(t, err)
	defer reader.Close()
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	scan.log = string(content)
	return scan
}

// logLine returns the only Job log line that has message.
func (s memberScan) logLine(t *testing.T, message string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(s.log, "\n") {
		if strings.Contains(line, message) {
			found = append(found, line)
		}
	}
	require.Len(t, found, 1, message)
	return found[0]
}

// complete runs a Media Scan that reads everything and completes.
func (f *memberFixture) complete(t *testing.T) memberScan {
	t.Helper()
	return f.scan(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED, entity.JobStatus_JOB_STATUS_COMPLETED)
}

// shardHealth returns the health the Library records on the member's parity shards, in their order.
func (f *memberFixture) shardHealth(t *testing.T, member *writtenMember) (health []entity.PositionHealth, details []*entity.PositionHealthDetail) {
	t.Helper()
	shards, err := f.exe.Lib().ListParityShards(t.Context(), library.ParityShardFilter{MediaID: member.media.ID})
	require.NoError(t, err)
	require.Len(t, shards, len(member.parity))
	for i, shard := range shards {
		require.Equal(t, member.parity[i].SHA256, shard.SHA256, "a check never changes what was written")
		require.Equal(t, member.parity[i].PayloadBytes, shard.PayloadBytes)
		require.True(t, proto.Equal(member.parity[i].Place, shard.Place))
		health, details = append(health, shard.HealthStatus), append(details, shard.HealthDetail)
	}
	return health, details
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
