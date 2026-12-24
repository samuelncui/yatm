package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const (
	seriesTestShard  = 4 << 20
	seriesTestRecord = 64 << 10
)

// seriesTestMedia is one medium of a kind, written and read through the kind's Backend; the tar Tapes use
// the Sessions behind it.
type seriesTestMedia struct {
	kind entity.MediaKind
	// room is what the medium takes, unless zero. readBack is a Disc's option, and drive its image, beside
	// which its burn finds what to damage and which identity to report.
	room     int64
	readBack bool
	drive    string
	// tape reports a tar Tape; root holds the files of any other medium.
	tape  bool
	root  string
	write func(t *testing.T, series *SeriesWrite, stored *Descriptor, choice *Compression) (WriteSession, error)
	read  func(t *testing.T, media *Descriptor) ReadSession
	// stored returns the bytes of the object at place, and change replaces them; nil removes the object.
	stored func(t *testing.T, place *entity.SeriesPlace) []byte
	change func(t *testing.T, place *entity.SeriesPlace, content []byte)
	// records returns what a Tape holds.
	records func() []tarTestRecord
}

// seriesTestKinds makes a blank medium of every kind.
var seriesTestKinds = []struct {
	name string
	make func(*testing.T) *seriesTestMedia
}{
	{"tar Tape", func(t *testing.T) *seriesTestMedia { return newSeriesTape(t, 64) }},
	{"tar Tape without LOCATE", func(t *testing.T) *seriesTestMedia { return newSeriesTape(t, 0) }},
	{"Volume", newSeriesVolume}, {"LTFS", newSeriesLTFS}, {"Disc", newSeriesDisc},
}

func forSeriesKinds(t *testing.T, test func(t *testing.T, medium *seriesTestMedia)) {
	for _, kind := range seriesTestKinds {
		t.Run(kind.name, func(t *testing.T) { test(t, kind.make(t)) })
	}
}

// seriesDrive is a drive whose cursor follows what it writes.
type seriesDrive struct{ *tarPositionDevice }

func (d *seriesDrive) Write(ctx context.Context, data []byte) (tape.RecordResult, error) {
	defer func() { d.cursor = len(d.records) }()
	return d.tarPositionDevice.Write(ctx, data)
}

func (d *seriesDrive) Filemarks(ctx context.Context, count uint32) error {
	defer func() { d.cursor = len(d.records) }()
	return d.tarPositionDevice.Filemarks(ctx, count)
}

func newSeriesTape(t *testing.T, addressBits uint32) *seriesTestMedia {
	drive := &seriesDrive{&tarPositionDevice{tarTestDevice: &tarTestDevice{}, bits: addressBits}}
	profile := entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, seriesTestRecord), "secret")
	options := func(media *Descriptor) TarSessionOptions {
		options := TarSessionOptions{Media: media, Mode: tape.RecordMode{MaximumBytes: seriesTestRecord, FixedBytes: seriesTestRecord},
			Release: func(context.Context) error { return nil }, Logger: quietLogger()}
		if addressBits != 0 {
			options.Navigator = drive
		}
		return options
	}
	m := &seriesTestMedia{kind: entity.MediaKind_MEDIA_KIND_TAPE, tape: true}
	m.write = func(t *testing.T, series *SeriesWrite, stored *Descriptor, choice *Compression) (WriteSession, error) {
		attempt := &Attempt{Logger: quietLogger(), Work: t.TempDir(), Compression: choice, Series: series}
		if err := attempt.checkSeries(t.Context(), stored == nil, stored); err != nil {
			return nil, err
		}
		if stored == nil {
			stored = &Descriptor{Kind: m.kind, Identity: "ABC001", Name: "one", Profile: proto.Clone(profile).(*entity.MediaProfile)}
			drive.records = nil
		}
		options := options(stored)
		options.Compression = choice
		drive.cursor = len(drive.records)
		for _, record := range drive.records {
			if record.mark {
				options.TapeFile++
			}
			options.Offset += uint64(len(record.data))
		}
		if m.room > 0 {
			options.Capacity = &TarCapacityOptions{Initial: capacitySample(m.room)}
		}
		if series == nil {
			return NewTarWriteSession(drive, options)
		}
		return openTapeSeries(t.Context(), attempt, drive, options)
	}
	m.read = func(t *testing.T, media *Descriptor) ReadSession {
		drive.cursor = 0
		session, err := newTarReadSession(drive, options(media))
		require.NoError(t, err)
		return session
	}
	files := func() (files [][]tarTestRecord) {
		for start, index := 0, 0; index < len(drive.records); index++ {
			if drive.records[index].mark {
				files = append(files, drive.records[start:index])
				start = index + 1
			}
		}
		return files
	}
	m.stored = func(t *testing.T, place *entity.SeriesPlace) (content []byte) {
		for _, record := range files()[place.GetTapeFile()] {
			content = append(content, record.data...)
		}
		return content
	}
	m.records = func() []tarTestRecord { return drive.records }
	m.change = func(t *testing.T, place *entity.SeriesPlace, content []byte) {
		require.NotNil(t, content, "a Tape file cannot be removed")
		for _, record := range files()[place.GetTapeFile()] {
			content = content[copy(record.data, content):]
		}
		require.Empty(t, content)
	}
	return m
}

func quietLogger() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

// seriesDirectoryMedia keeps the objects of m as the files of a directory.
func seriesDirectoryMedia(m *seriesTestMedia, root string) *seriesTestMedia {
	m.root = root
	m.stored = func(t *testing.T, place *entity.SeriesPlace) []byte {
		content, err := os.ReadFile(filepath.Join(root, place.GetPath()))
		require.NoError(t, err)
		return content
	}
	m.change = func(t *testing.T, place *entity.SeriesPlace, content []byte) {
		filename := filepath.Join(root, place.GetPath())
		if content == nil {
			require.NoError(t, os.Remove(filename))
			return
		}
		require.NoError(t, os.WriteFile(filename, content, 0o600))
	}
	return m
}

func newSeriesVolume(t *testing.T) *seriesTestMedia {
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, nil)
	m := &seriesTestMedia{kind: entity.MediaKind_MEDIA_KIND_VOLUME}
	m.write = func(t *testing.T, series *SeriesWrite, stored *Descriptor, choice *Compression) (WriteSession, error) {
		backend, attempt := f.backend.open(choice)
		backend.(*volumeBackend).capacity = func(string) (int64, int64, error) {
			room := m.room
			if room == 0 {
				room = 1 << 30
			}
			return 8 << 40, room, nil
		}
		attempt.Series = series
		target := &entity.ArchiveMediaTarget{Kind: m.kind, Device: diskDevice, Name: "one", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
		if stored == nil {
			target.Mode = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT
		} else {
			f.registered[stored.Identity] = stored
		}
		session, err := backend.OpenWrite(t.Context(), attempt, target)
		if err != nil {
			f.endAttempt(f.backend.jobID)
		}
		return session, err
	}
	m.read = func(t *testing.T, media *Descriptor) ReadSession {
		f.endAttempt(f.backend.jobID)
		session, err := f.backend.newVolumeDiskReadSession(t.Context(), f.request(), media, f.identify(t))
		require.NoError(t, err)
		return session
	}
	return seriesDirectoryMedia(m, f.data)
}

// ltfsIndexScript writes the Index of the tree below ROOT as LTFS captures it at unmount. A file named in
// ROOT.short is as long there as that file says.
const ltfsIndexScript = `
emit() {
	echo "<directory><name>$2</name><contents>"
	for entry in "$1"/* "$1"/.[!.]*; do
		[ -e "$entry" ] || continue
		if [ -d "$entry" ]; then emit "$entry" "$(basename "$entry")"; continue; fi
		size=$(wc -c < "$entry" | tr -d ' ')
		if [ -e "%[1]s.short" ] && [ "$(cut -d' ' -f1 "%[1]s.short")" = "${entry#%[1]s/}" ]; then size=$(cut -d' ' -f2 "%[1]s.short"); fi
		echo "<file><name>$(basename "$entry")</name><length>$size</length><extentinfo><extent><partition>b</partition><startblock>5</startblock><byteoffset>0</byteoffset><bytecount>$size</bytecount><fileoffset>0</fileoffset></extent></extentinfo></file>"
	done
	echo "</contents></directory>"
}
{ echo "<ltfsindex>"; emit "%[1]s" root; echo "</ltfsindex>"; } > "$TAPE_DIR/ABC001.schema"
rm -f "$MOUNT_POINT"
mkdir -p "$MOUNT_POINT"`

func newSeriesLTFS(t *testing.T) *seriesTestMedia {
	t.Setenv("TMPDIR", t.TempDir())
	root := filepath.Join(t.TempDir(), "cartridge")
	require.NoError(t, os.Mkdir(root, 0o755))
	noop := writeTestScript(t, "noop", "")
	f := newLTFSFixture(t, device.TapeScripts{
		ReadInfo: writeTestScript(t, "info", `echo '{"barcode":"ABC001"}' > "$OUT"`), Encrypt: noop,
		Mkfs:   writeTestScript(t, "mkfs", fmt.Sprintf(`rm -rf "%[1]s"; mkdir "%[1]s"`, root)),
		Mount:  writeTestScript(t, "mount", fmt.Sprintf(`rmdir "$MOUNT_POINT"; ln -s "%s" "$MOUNT_POINT"`, root)),
		Umount: writeTestScript(t, "umount", fmt.Sprintf(ltfsIndexScript, root)),
	})
	backend := &ltfsBackend{tapes: f.tapes}
	renew := func() {
		f.leases.Release()
		f.leases = f.queue.NewLeases()
	}
	t.Cleanup(func() { f.leases.Release() })
	m := &seriesTestMedia{kind: entity.MediaKind_MEDIA_KIND_TAPE}
	attempt := func(media *Descriptor) *Attempt {
		attempt := f.attempt(media)
		attempt.Logger = quietLogger()
		attempt.TapeSettings = func(context.Context, string) (*TapeSettings, error) {
			return &TapeSettings{ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL}, nil
		}
		return attempt
	}
	m.write = func(t *testing.T, series *SeriesWrite, stored *Descriptor, choice *Compression) (WriteSession, error) {
		renew()
		attempt := attempt(stored)
		attempt.Series, attempt.Compression = series, choice
		target := &entity.ArchiveMediaTarget{Kind: m.kind, Device: f.device, Identity: "ABC001", Name: "one", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
		if stored == nil {
			target.Mode, target.Profile = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.NewTapeProfile(nil, "")
		}
		session, err := backend.OpenWrite(t.Context(), attempt, target)
		if err != nil {
			renew()
		}
		return session, err
	}
	m.read = func(t *testing.T, media *Descriptor) ReadSession {
		renew()
		require.NoError(t, f.tapes.Acquire(t.Context(), f.leases, f.device, nil))
		session, err := backend.OpenRead(t.Context(), attempt(media), &entity.ReadMediaTarget{Kind: m.kind, Device: f.device}, media, &device.Identification{Identity: "ABC001"})
		require.NoError(t, err)
		return session
	}
	return seriesDirectoryMedia(m, root)
}

func newSeriesDisc(t *testing.T) *seriesTestMedia {
	// The burn copies every listed file into a tree beside the image, which the mount links.
	t.Setenv("TMPDIR", t.TempDir())
	drive := filepath.Join(t.TempDir(), "disc.img")
	m := &seriesTestMedia{kind: entity.MediaKind_MEDIA_KIND_DISC}
	scripts := device.DiscScripts{
		Info: writeTestScript(t, "info", `if [ -s "$DEVICE" ]; then
	printf '{"identity":"%s","format":"iso9660","label":"one","blank":false}' "$(cat "$DEVICE")" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":%s}' "$(cat "$DEVICE.room")" > "$OUT"
fi`),
		Burn: writeTestScript(t, "burn", `rm -rf "$DEVICE.tree"; mkdir "$DEVICE.tree"
cp "$FILE_LIST" "$DEVICE.list"
tab=$(printf '\t')
while IFS="$tab" read -r disc source; do
	mkdir -p "$DEVICE.tree/$(dirname "$disc")"
	cp "$source" "$DEVICE.tree/$disc"
done < "$FILE_LIST"
if [ -e "$DEVICE.damage" ]; then
	printf '\125' | dd of="$DEVICE.tree/$(cut -d' ' -f1 "$DEVICE.damage")" bs=1 seek="$(cut -d' ' -f2 "$DEVICE.damage")" count=1 conv=notrunc 2>/dev/null
fi
if [ -e "$DEVICE.identity" ]; then cp "$DEVICE.identity" "$DEVICE"; else printf '%s' "$MEDIA_IDENTITY" > "$DEVICE"; fi`),
		Mount:  writeTestScript(t, "mount", `rmdir "$MOUNT_POINT"; ln -s "$DEVICE.tree" "$MOUNT_POINT"`),
		Umount: writeTestScript(t, "umount", `rm -rf "$MOUNT_POINT"; mkdir -p "$MOUNT_POINT"`),
	}
	queue, work := device.NewQueue(), t.TempDir()
	discs := device.NewDiscs(queue, []string{drive}, scripts, work)
	backend, leases := &discBackend{discs: discs}, queue.NewLeases()
	t.Cleanup(func() { leases.Release() })
	attempt := func() *Attempt {
		leases.Release()
		leases = queue.NewLeases()
		return &Attempt{JobID: 1, Leases: leases, Logger: quietLogger(), Work: work}
	}
	m.write = func(t *testing.T, series *SeriesWrite, stored *Descriptor, choice *Compression) (WriteSession, error) {
		require.Nil(t, stored, "a Disc is always burned new")
		room := m.room
		if room == 0 {
			room = 100 << 20
		}
		require.NoError(t, os.WriteFile(drive, nil, 0o600))
		require.NoError(t, os.WriteFile(drive+".room", []byte(strconv.FormatInt(room, 10)), 0o600))
		attempt := attempt()
		attempt.Series, attempt.Compression = series, choice
		return backend.OpenWrite(t.Context(), attempt, &entity.ArchiveMediaTarget{Kind: m.kind, Device: drive, Name: "one",
			Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, ReadBack: proto.Bool(m.readBack)})
	}
	m.read = func(t *testing.T, media *Descriptor) ReadSession {
		attempt := attempt()
		require.NoError(t, discs.Acquire(t.Context(), attempt.Leases, drive, nil))
		identified, err := discs.Identify(t.Context(), attempt.Leases, drive, attempt.Logger)
		require.NoError(t, err)
		session, err := backend.OpenRead(t.Context(), attempt, &entity.ReadMediaTarget{Kind: m.kind, Device: drive}, media, identified)
		require.NoError(t, err)
		return session
	}
	seriesDirectoryMedia(m, drive+".tree")
	m.drive = drive
	return m
}

// seriesMember plays the caller of the member writes of one medium: it keeps the Library's record and the
// local copy of the data area.
type seriesMember struct {
	medium *seriesTestMedia
	number int
	parity []ParityShardWrite
	// media is the record, nil until the member is registered; places are those of its parity shards.
	media  *Descriptor
	places []*entity.SeriesPlace
	// area is the local data area with the bytes of a running write; recorded is its recorded length.
	area     []byte
	recorded int
	// data is what the data area may take, tapErr what the local copy fails with, written the parity
	// progress.
	data    int64
	tapErr  error
	written int64
	// refused, when set, is why the Library does not register the member.
	refused error
	files   []*seriesTestFile
}

// seriesTestFile is a file offered to a member write; request reads its published copy.
type seriesTestFile struct {
	name    string
	data    []byte
	target  TargetRef
	storage *entity.StoragePosition
	stored  *int64
}

func (f *seriesTestFile) request() ReadRequest {
	return ReadRequest{Path: f.name, Storage: f.storage, StoredSize: f.stored}
}

func newSeriesMember(medium *seriesTestMedia, number int, payloads ...[]byte) *seriesMember {
	m := &seriesMember{medium: medium, number: number, data: 2 * seriesTestShard}
	for index, payload := range payloads {
		m.parity = append(m.parity, seriesTestParity(number-len(payloads)+index, len(payloads)-index, payload))
	}
	return m
}

func seriesTestSeries() *entity.MediaSeries {
	return &entity.MediaSeries{Id: 7, Name: "photos", K: 2, M: 2, ShardSizeBytes: seriesTestShard,
		Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256, CreatedAtNs: 1_700_000_000_000_000_000}
}

// seriesTestParity is a stand-in parity shard with three files.
func seriesTestParity(group, index int, payload []byte) ParityShardWrite {
	sum := sha256.Sum256(payload)
	return ParityShardWrite{
		Header: &entity.ParityShardHeader{
			Series: seriesTestSeries(), Group: int64(group), Index: uint32(index), PayloadBytes: int64(len(payload)), PayloadSha256: hex.EncodeToString(sum[:]),
			DataShards: []*entity.ParityShardSource{{SeriesNumber: int64(group), MediaKind: entity.MediaKind_MEDIA_KIND_VOLUME, MediaIdentity: "0b5a", Index: 1,
				ValidLengthBytes: int64(len(payload)), Coefficient: 3,
				DataObjects: []*entity.SeriesDataObject{{Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/1.tar.zst"}}, LengthBytes: int64(len(payload))}}}},
			OtherParityShards: []*entity.SeriesParityShard{{Group: int64(group), Index: uint32(3 - index), SeriesNumber: int64(group + 3 - index)}},
		},
		Payload: bytes.NewReader(payload),
		Files: func(_ context.Context, yield func([]byte) error) error {
			for file := range 3 {
				if err := yield(fmt.Appendf(nil, `{"type":"position","data":{"path":"group-%d/file-%d"}}`, group, file)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// open starts the member's next write.
func (m *seriesMember) open(t *testing.T, choice *Compression) (WriteSession, error) {
	t.Helper()
	series := &SeriesWrite{
		Write: uint64(len(m.objects())) + 1, DataBytes: m.data - int64(m.recorded),
		Accepted: func(p []byte) error {
			m.area = append(m.area, p...)
			return m.tapErr
		},
	}
	if m.media == nil {
		series.Header = &entity.SeriesMediaHeader{Series: seriesTestSeries(), SeriesNumber: int64(m.number), WrittenAtNs: 1_700_000_000_123_456_789}
		series.Parity = m.parity
		series.ParityWritten = func(bytes int64) { m.written += bytes }
		series.Register = func(_ context.Context, media *Descriptor, places []*entity.SeriesPlace) (*Descriptor, error) {
			if m.refused != nil {
				return nil, m.refused
			}
			// The record is the caller's own value, as the Library returns one.
			registered := *media
			registered.ID, registered.Profile = 11, proto.Clone(media.Profile).(*entity.MediaProfile)
			registered.Profile.Series = &entity.SeriesMemberProfile{WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING}
			m.media, m.places = &registered, places
			return m.media, nil
		}
	}
	return m.medium.write(t, series, m.media, choice)
}

// headerPlace is where the member's Media header lies.
func (m *seriesMember) headerPlace() *entity.SeriesPlace {
	if m.medium.tape {
		return &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{}}
	}
	return &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: seriesHeaderPath}}
}

func (m *seriesMember) objects() []*entity.SeriesDataObject {
	if m.media == nil {
		return nil
	}
	return m.media.Profile.Series.DataObjects
}

// add writes one file of a write as the engine does.
func (m *seriesMember) add(t *testing.T, session WriteSession, name string, data []byte) (*seriesTestFile, error) {
	t.Helper()
	target, err := session.Target(name, int64(len(data)))
	require.NoError(t, err)
	require.Nil(t, target.Encoding)
	require.Empty(t, target.Path, "a member takes no plain file")
	file := &seriesTestFile{name: target.MediaPath, data: data, target: target}
	writer, err := target.Content.Open(t.Context(), transfer.ContentMetadata{Info: tarTestInfo{name: name, size: int64(len(data))}})
	if err != nil {
		return file, err
	}
	if _, err := writeContent(writer, data); err != nil {
		return file, errors.Join(err, writer.Finish(nil, err))
	}
	if err := finishTarTestMember(writer, data); err != nil {
		return file, err
	}
	m.files = append(m.files, file)
	return file, nil
}

// finish ends a write and settles the record and the local data area with its result, as the Archive does.
// It returns the published files.
func (m *seriesMember) finish(t *testing.T, session WriteSession, cause error) ([]*seriesTestFile, *WriteResult, error) {
	t.Helper()
	files := m.files
	m.files = nil
	result, err := session.Finalize(context.WithoutCancel(t.Context()), cause)
	if err != nil {
		require.Nil(t, result)
		require.ErrorIs(t, err, ErrFinalizeUnusable)
		m.area = m.area[:m.recorded]
		return nil, nil, err
	}
	require.Nil(t, result.Inventory)
	require.Equal(t, m.media.ID, result.Media.ID, "the result names the recorded member")
	var published []*seriesTestFile
	for _, file := range files {
		staged, stored := file.target.Position()
		require.NotNil(t, staged)
		file.storage, err = result.FinalizeStorage(staged, stored)
		require.NoError(t, err)
		if file.stored = stored; file.storage != nil {
			published = append(published, file)
		}
	}
	if result.DataObject == nil {
		require.Empty(t, published, "a published file lies in a data object")
		m.area = m.area[:m.recorded]
		return nil, result, nil
	}
	require.NotEmpty(t, published)
	m.area = m.area[:m.recorded+int(result.DataObject.LengthBytes)]
	m.recorded = len(m.area)
	m.media.Profile.Series.DataObjects = append(m.media.Profile.Series.DataObjects, result.DataObject)
	m.checkArea(t)
	return published, result, nil
}

// checkArea checks that the data objects on the medium are the local data area byte for byte.
func (m *seriesMember) checkArea(t *testing.T) {
	t.Helper()
	var area []byte
	for _, object := range m.objects() {
		content := m.medium.stored(t, object.Place)
		require.LessOrEqual(t, object.LengthBytes, int64(len(content)))
		area = append(area, content[:object.LengthBytes]...)
	}
	require.Equal(t, sha256.Sum256(m.area), sha256.Sum256(area), "the local data area differs from the medium's")
	require.LessOrEqual(t, int64(len(area)), m.data)
}

// writeAll writes files as one normal write.
func (m *seriesMember) writeAll(t *testing.T, choice *Compression, files map[string][]byte) []*seriesTestFile {
	t.Helper()
	session, err := m.open(t, choice)
	require.NoError(t, err)
	for _, name := range sortedNames(files) {
		_, err := m.add(t, session, name, files[name])
		require.NoError(t, err)
	}
	published, result, err := m.finish(t, session, nil)
	require.NoError(t, err)
	require.NoError(t, result.Stop)
	require.Len(t, published, len(files))
	return published
}

func sortedNames(files map[string][]byte) []string {
	return slices.Sorted(maps.Keys(files))
}

// seriesChoices are the Compression choices of a member write.
func seriesChoices() []*Compression {
	return []*Compression{nil, tarTestCompression(compression.Zstd), tarTestCompression(compression.LZ4)}
}
