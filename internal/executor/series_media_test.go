package executor

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// seriesTapes writes the members of a series to tar Tapes through the Media layer, as an Archive does.
type seriesTapes struct {
	*seriesFixture
	jobID  int64
	drives map[int]*tapetest.Drive
	hold   *SeriesHold
}

func newSeriesTapes(t *testing.T, k, m int, shardSize int64) *seriesTapes {
	f := &seriesTapes{seriesFixture: newSeriesFixture(t, k, m, shardSize, false), drives: make(map[int]*tapetest.Drive)}
	f.exe.endAttempt(seriesTestJob)
	f.jobID = createTestCatalogJob(t, f.exe, entity.JobKind_JOB_KIND_ARCHIVE).ID
	t.Cleanup(func() { f.exe.endAttempt(f.jobID) })
	return f
}

// load starts a new attempt with the Tape of a member in the drive.
func (f *seriesTapes) load(number int) *mediapkg.Attempt {
	f.t.Helper()
	drive := f.drives[number]
	if drive == nil {
		drive = tapetest.NewDrive()
		drive.Barcode = fmt.Sprintf("SER%03dL5", number)
		f.drives[number] = drive
	}
	f.exe.endAttempt(f.jobID)
	installTarFixtureScript(f.t, f.exe, drive)
	require.NoError(f.t, f.exe.beginAttempt(f.jobID, func(error) {}))
	attempt, err := f.exe.newAttempt(f.jobID, nil, nil, entity.MediaKind_MEDIA_KIND_TAPE)
	require.NoError(f.t, err)
	attempt.Compression = &mediapkg.Compression{}
	f.hold, err = f.exe.HoldSeries(context.Background(), f.jobID, f.series.ID)
	require.NoError(f.t, err)
	return attempt
}

// member writes files to a new member, or to the last one when it is given, and returns its record. The
// data area's local copy and records follow the write as the design orders them.
func (f *seriesTapes) member(last *library.Media, files map[string][]byte) *library.Media {
	f.t.Helper()
	ctx := context.Background()
	target := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED)
	number := len(f.drives) + 1
	if last != nil {
		number, target.Mode, target.Profile = int(*last.SeriesNumber), entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, nil
	}
	target.Identity = fmt.Sprintf("SER%03d", number)
	attempt := f.load(number)
	var area *DataArea
	openArea := func(mediaID int64) {
		var err error
		area, err = f.hold.OpenDataArea(ctx, mediaID)
		require.NoError(f.t, err)
	}
	attempt.Series = &mediapkg.SeriesWrite{Write: 1, Accepted: func(p []byte) error { return area.Append(p) }}
	recorded := int64(0)
	if last != nil {
		openArea(last.ID)
		recorded = area.Length()
	} else {
		// A new member's data area opens before the member has a record, which some Media get only at the end.
		var shards []*LocalParityShard
		attempt.Series.Header, attempt.Series.Parity, shards = f.parityArea(number)
		openArea(0)
		attempt.Series.Register = func(ctx context.Context, media *mediapkg.Descriptor, places []*entity.SeriesPlace) (*mediapkg.Descriptor, error) {
			require.Len(f.t, places, len(shards))
			var records []*library.ParityShard
			for index, shard := range shards {
				shard.Record.Place = places[index]
				records = append(records, shard.Record)
				require.NoError(f.t, shard.Close())
			}
			profile, seriesNumber := proto.Clone(media.Profile).(*entity.MediaProfile), int64(number)
			profile.Series = &entity.SeriesMemberProfile{}
			registered, err := f.hold.RegisterMember(ctx, &library.Media{Kind: media.Kind, Identity: media.Identity, Name: media.Name,
				Profile: profile, SeriesID: &f.series.ID, SeriesNumber: &seriesNumber}, records)
			if err != nil {
				return nil, err
			}
			last = registered
			area.Bind(registered.ID)
			return descriptorOf(registered), nil
		}
	}
	attempt.Series.DataBytes = int64(f.params.K)*f.params.ShardSize - recorded

	// Write the files one after another.
	backend, err := f.exe.backends().ForWrite(ctx, attempt, target)
	require.NoError(f.t, err)
	session, err := newTarFixtureWriteSession(backend.OpenWrite(ctx, attempt, target))
	require.NoError(f.t, err)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		tarWriteFixtureMember(f.t, session, name, files[name])
	}
	result, err := session.Finalize(ctx, nil)
	require.NoError(f.t, err)
	require.NoError(f.t, result.Stop)

	// Record what the Tape kept, then publish the files.
	require.NotNil(f.t, result.DataObject)
	if length := recorded + result.DataObject.LengthBytes; length < area.Length() {
		require.NoError(f.t, area.Truncate(length))
	}
	require.Equal(f.t, recorded+result.DataObject.LengthBytes, area.Length())
	member, err := area.Record(ctx, result.DataObject.Place, false)
	require.NoError(f.t, err)
	require.NoError(f.t, area.Close())
	_, err = f.exe.lib.CommitMedia(ctx, member, func(ctx context.Context, yield func(*library.MediaFile) error) error {
		return tarFixtureInventory(session, result, ctx, func(file *tarFixtureFile) error {
			return yield(&library.MediaFile{Path: file.Path, Size: file.Size, Mode: 0o600, StoredSize: file.StoredSize, StorageMetadata: file.Storage.Metadata})
		})
	})
	require.NoError(f.t, err)

	// The data area on Tape is every recorded Tape file, whole.
	f.areas[number] = nil
	for _, object := range member.Profile.Series.DataObjects {
		content := f.tapeFile(number, object.Place.GetTapeFile())
		require.EqualValues(f.t, len(content), object.LengthBytes)
		f.areas[number] = append(f.areas[number], content...)
	}
	return member
}

// parityArea opens what the next member carries, once it is computed.
func (f *seriesTapes) parityArea(want int) (*entity.SeriesMediaHeader, []mediapkg.ParityShardWrite, []*LocalParityShard) {
	f.t.Helper()
	ctx := context.Background()
	number, places, err := f.hold.NextMember(ctx)
	require.NoError(f.t, err)
	require.Equal(f.t, want, number)
	var writes []mediapkg.ParityShardWrite
	var shards []*LocalParityShard
	for _, place := range places {
		require.NoError(f.t, f.hold.Wait(ctx, place.Group, nil))
		shard, err := f.hold.OpenParityShard(ctx, place, false)
		require.NoError(f.t, err)
		shards = append(shards, shard)
		writes = append(writes, mediapkg.ParityShardWrite{Header: shard.Header, Payload: shard.Payload(ctx),
			Files: func(ctx context.Context, yield func([]byte) error) error {
				return f.hold.WalkShardFiles(ctx, shard.Record, yield)
			}})
	}
	return &entity.SeriesMediaHeader{Series: f.series.ToEntity(), SeriesNumber: int64(number), WrittenAtNs: 1_700_000_000_000_000_000}, writes, shards
}

// fileList returns the lines of the files that a parity shard's data shards cover.
func (f *seriesTapes) fileList(record *library.ParityShard) (lines [][]byte) {
	f.t.Helper()
	ctx := context.Background()
	for _, source := range record.DataShards.DataShards {
		member, err := f.exe.lib.GetMedia(ctx, source.MediaId)
		require.NoError(f.t, err)
		positions, err := f.exe.lib.ListMediaFilePositions(ctx, member.ID, "", 1000)
		require.NoError(f.t, err)
		from := int64(source.Index-1) * f.params.ShardSize
		for _, position := range positions {
			start := int64(0)
			for _, object := range member.Profile.Series.DataObjects {
				if object.Place.GetTapeFile() == position.StorageMetadata.GetTar().TapeFile {
					start += int64(position.StorageMetadata.GetTar().OffsetBytes - object.Place.OffsetBytes)
					break
				}
				start += object.LengthBytes
			}
			if start >= from+source.ValidLengthBytes || start+*position.StoredSize <= from {
				continue
			}
			line, err := library.PositionRecord(position)
			require.NoError(f.t, err)
			lines = append(lines, line)
		}
	}
	return lines
}

// tapeFile returns the bytes of one Tape file of a member.
func (f *seriesTapes) tapeFile(number int, file uint64) (content []byte) {
	for _, record := range f.drives[number].Records {
		switch {
		case record.Mark && file == 0:
			return content
		case record.Mark:
			file--
		case file == 0:
			content = append(content, record.Data...)
		}
	}
	f.t.Fatalf("Tape %d has no Tape file %d", number, file)
	return nil
}

// packedFiles returns the files of a parity shard's Tape file as the public tools extract them, by base name.
func (f *seriesTapes) packedFiles(number int, file uint64) map[string]string {
	f.t.Helper()
	files := make(map[string]string)
	reader := tar.NewReader(compression.NewStreamReader(bytes.NewReader(f.tapeFile(number, file))))
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return files
		}
		require.NoError(f.t, err)
		if header.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(reader)
			require.NoError(f.t, err)
			files[path.Base(header.Name)] = string(content)
		}
	}
}

func TestSeriesMembersOnTape(t *testing.T) {
	// k + m + 1 members in a row reach the state in which each carries m parity shards of full groups. The
	// first member is appended to once.
	const k, m = 2, 2
	ctx := context.Background()
	f := newSeriesTapes(t, k, m, 1<<20)
	member := f.member(nil, map[string][]byte{"1/first": f.random(700_000)})
	member = f.member(member, map[string][]byte{"1/second": f.random(500_000), "1/empty": nil})
	require.Len(t, member.Profile.Series.DataObjects, 2)
	members := []*library.Media{member}
	for number := 2; number <= k+m+1; number++ {
		members = append(members, f.member(nil, map[string][]byte{
			fmt.Sprintf("%d/large", number): f.random(900_000 + number*1000), fmt.Sprintf("%d/small", number): f.random(number * 7000),
		}))
	}
	f.idle()

	for index, member := range members {
		number := index + 1
		media := descriptorOf(member)
		f.load(number)
		target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0",
			ExpectedMediaId: member.ID, ExpectedIdentity: member.Identity, ExpectedProfile: member.Profile}
		read, err := openRead(ctx, f.exe.newAttemptFixture(f.jobID, nil, nil), target)
		require.NoError(t, err)

		// Tape file 0 is the Media header, which names the parity area behind it.
		header, err := mediapkg.ReadSeriesHeader(ctx, read)
		require.NoError(t, err)
		require.True(t, proto.Equal(f.series.ToEntity(), header.Series))
		require.EqualValues(t, number, header.SeriesNumber)
		require.Equal(t, media.Identity, header.MediaIdentity)
		require.EqualValues(t, 4096, header.Tar.GetRecordBytes())
		require.False(t, header.Closing)
		carried := f.params.MemberParity(number)
		require.Len(t, carried, min(m, number-1))
		require.Len(t, header.ParityShards, len(carried))
		records, err := f.exe.lib.ListParityShards(ctx, library.ParityShardFilter{MediaID: member.ID})
		require.NoError(t, err)
		require.Len(t, records, len(carried))

		// Tape files 1 … P are the parity shards in ascending group order; the data follows.
		for index, shard := range carried {
			record := records[index]
			require.EqualValues(t, index+1, record.Place.GetTapeFile())
			require.EqualValues(t, shard.Group, header.ParityShards[index].Group)
			require.EqualValues(t, shard.Index, header.ParityShards[index].Index)
			facts, err := mediapkg.CheckParityShard(ctx, read, record.Place, nil)
			require.NoError(t, err)
			require.EqualValues(t, record.GroupNumber, facts.Group)
			require.EqualValues(t, record.ShardIndex, facts.Index)
			require.Equal(t, hex.EncodeToString(record.SHA256), facts.PayloadSha256)
			require.Len(t, facts.DataShards, len(record.DataShards.DataShards))
			for position, source := range facts.DataShards {
				holder := members[source.SeriesNumber-1]
				require.Equal(t, holder.Identity, source.MediaIdentity)
				require.Equal(t, holder.Kind, source.MediaKind)
				require.Equal(t, record.DataShards.DataShards[position].Coefficient, source.Coefficient)
				require.Equal(t, record.DataShards.DataShards[position].ValidLengthBytes, source.ValidLengthBytes)
				require.Len(t, source.DataObjects, len(holder.Profile.Series.DataObjects))
			}
			require.Len(t, facts.OtherParityShards, m-1)
			for _, other := range facts.OtherParityShards {
				require.EqualValues(t, f.params.ParityMember(parity.ParityShard{Group: int(other.Group), Index: int(other.Index)}), other.SeriesNumber)
			}

			// The payload is the parity of the data areas as they are on the Tapes, and the file list has the
			// lines of a Library backup.
			opened, err := mediapkg.OpenParityShard(ctx, read, record.Place)
			require.NoError(t, err)
			reader, err := opened.Payload(ctx, 0, record.PayloadBytes)
			require.NoError(t, err)
			payload, err := io.ReadAll(reader)
			require.NoError(t, errors.Join(err, reader.Close()))
			f.checkParity(shard, payload, record)
			list := f.fileList(record)
			require.NotEmpty(t, list)
			var backup bytes.Buffer
			require.NoError(t, f.exe.lib.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION}))
			for _, line := range list {
				require.Contains(t, strings.Split(backup.String(), "\n"), string(line))
			}
			require.Equal(t, string(bytes.Join(append(list, nil), []byte("\n"))), f.packedFiles(number, record.Place.GetTapeFile())["files.jsonl"])
		}
		require.EqualValues(t, len(carried)+1, member.Profile.Series.DataObjects[0].Place.GetTapeFile())
		require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	}
}
