package apis_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"
)

type seriesFixture struct {
	exe      *executor.Executor
	lib      *library.Library
	db       *gorm.DB // the Library's
	jobs     *gorm.DB // the Executor's
	settings *settingspkg.Module
	media    entity.MediaServiceClient
}

func newSeriesFixture(t *testing.T) *seriesFixture {
	t.Helper()
	libraryDB := resourcetest.OpenCatalog(t)
	appSettings := settingspkg.New(libraryDB, settingspkg.PreviewDefinition{})
	lib := library.NewWithSettings(libraryDB, appSettings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, appSettings.AutoMigrate())
	f := &seriesFixture{lib: lib, db: libraryDB, jobs: resourcetest.OpenCatalog(t), settings: appSettings}
	f.serve(t, executor.Paths{Work: t.TempDir()})
	return f
}

// serve starts the services over the fixture's stores with the configured paths, as a restart does.
func (f *seriesFixture) serve(t *testing.T, paths executor.Paths) {
	t.Helper()
	f.exe = executor.New(f.jobs, f.lib, f.settings, nil, paths, executor.Scripts{}, nil)
	require.NoError(t, f.exe.AutoMigrate())
	f.media = entity.NewMediaServiceClient(domainConnection(t, apis.New(f.lib, f.exe, f.settings)))
}

// member registers a Volume as member number of a 2+2 series whose first data shard alone holds data.
func (f *seriesFixture) member(t *testing.T, seriesID, number int64) *library.Media {
	t.Helper()
	params := parity.Params{K: 2, M: 2}
	first, _ := params.DataGroup(parity.DataShard{Member: int(number), Index: 1})
	second, _ := params.DataGroup(parity.DataShard{Member: int(number), Index: 2})
	profile := entity.NewVolumeProfile("", false)
	profile.Series = &entity.SeriesMemberProfile{
		WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED,
		DataShards: []*entity.SeriesDataShard{{Index: 1, Group: int64(first), ValidLengthBytes: 1}, {Index: 2, Group: int64(second)}},
	}
	media, err := f.lib.CreateMedia(context.Background(), &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: fmt.Sprintf("member-%d-%d", seriesID, number), Name: fmt.Sprintf("Member %d", number),
		Profile: profile, SeriesID: &seriesID, SeriesNumber: &number})
	require.NoError(t, err)
	return media
}

func (f *seriesFixture) parityShard(t *testing.T, seriesID int64, holder *library.Media, group int64, index int) {
	t.Helper()
	sum := sha256.Sum256(nil)
	require.NoError(t, f.db.Create(&library.ParityShard{
		SeriesID: seriesID, GroupNumber: group, ShardIndex: index, MediaID: holder.ID, PayloadBytes: 1, SHA256: sum[:],
		Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: fmt.Sprintf(".yatm/parity/%d-%d.tar.zst", group, index)}},
	}).Error)
}

func TestCreateSeriesSizesShardsFromCapacity(t *testing.T) {
	ctx := context.Background()
	fixture := newSeriesFixture(t)

	// The shard size is capacity / (k + m), rounded down to a whole MiB and at least 1 MiB.
	for _, test := range []struct {
		k, m     uint32
		capacity int64
		want     int64
	}{
		{k: 4, m: 2, capacity: 1_500_000_000_000, want: 1_500_000_000_000 / 6 >> 20 << 20},
		{k: 4, m: 2, capacity: 6 << 20, want: 1 << 20},
		{k: 4, m: 2, capacity: 6<<20 - 1, want: 1 << 20},
		{k: 255, m: 1, capacity: 1, want: 1 << 20},
	} {
		reply, err := fixture.media.CreateSeries(ctx, &entity.CreateSeriesRequest{Name: " Yearly ", K: test.k, M: test.m, CapacityBytes: test.capacity})
		require.NoError(t, err)
		require.Equal(t, test.want, reply.Series.ShardSizeBytes, test)
		require.Equal(t, "Yearly", reply.Series.Name)
		require.Equal(t, entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256, reply.Series.Code)
		require.Nil(t, reply.Series.ClosedAtNs)
	}

	// Out-of-range k or m, a missing capacity and an empty name are invalid arguments.
	for _, request := range []*entity.CreateSeriesRequest{
		{Name: "s", K: 0, M: 2, CapacityBytes: 1 << 30},
		{Name: "s", K: 4, M: 0, CapacityBytes: 1 << 30},
		{Name: "s", K: 200, M: 57, CapacityBytes: 1 << 30},
		{Name: "s", K: 1 << 31, M: 1 << 31, CapacityBytes: 1 << 30},
		{Name: "s", K: 4, M: 2},
		{Name: " ", K: 4, M: 2, CapacityBytes: 1 << 30},
	} {
		_, err := fixture.media.CreateSeries(ctx, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "request=%v", request)
	}
	listed, err := fixture.media.ListSeries(ctx, &entity.ListSeriesRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Series, 4)
}

func TestInspectAndDeleteSeries(t *testing.T) {
	ctx := context.Background()
	fixture := newSeriesFixture(t)
	created, err := fixture.media.CreateSeries(ctx, &entity.CreateSeriesRequest{Name: "Archive", K: 2, M: 2, CapacityBytes: 4 << 30})
	require.NoError(t, err)
	series := created.Series

	// Three members hold data in groups 1, 2 and 3; groups 1 and 2 have parity shards on later members.
	first := fixture.member(t, series.Id, 1)
	second := fixture.member(t, series.Id, 2)
	third := fixture.member(t, series.Id, 3)
	fixture.parityShard(t, series.Id, second, 1, 1)
	fixture.parityShard(t, series.Id, third, 1, 2)
	fixture.parityShard(t, series.Id, third, 2, 1)

	// Without scratch directories, a member's parity on Media is its weakest group holding data.
	inspected, err := fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id})
	require.NoError(t, err)
	require.Equal(t, series.Id, inspected.Series.Id)
	require.Nil(t, inspected.DataShardScratchBytes)
	require.Nil(t, inspected.ParityShardScratchBytes)
	require.Len(t, inspected.Members, 3)
	onMedia := make([]uint32, 0, 3)
	for index, member := range inspected.Members {
		require.Equal(t, int64(index+1), member.Media.SeriesNumber)
		require.Equal(t, series.Id, member.Media.SeriesId)
		require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, member.Media.WriteState)
		require.Nil(t, member.Media.Profile.Series, "the series facts are reported as fields")
		onMedia = append(onMedia, member.GetParityOnMedia())
	}
	require.Equal(t, []uint32{2, 1, 0}, onMedia)

	// A parity shard whose latest check failed counts at the member that holds it.
	unhealthy := func() (counts []uint32) {
		inspected, err := fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id})
		require.NoError(t, err)
		for _, member := range inspected.Members {
			counts = append(counts, member.UnhealthyParityShardCount)
		}
		return counts
	}
	require.Equal(t, []uint32{0, 0, 0}, unhealthy())
	held, err := fixture.lib.ListParityShards(ctx, library.ParityShardFilter{MediaID: third.ID})
	require.NoError(t, err)
	require.NoError(t, fixture.lib.SetParityShardHealth(ctx, held[0].ID, entity.PositionHealth_POSITION_HEALTH_DAMAGED, 1, 0))
	require.Equal(t, []uint32{0, 0, 1}, unhealthy())

	// A computation that cannot start is reported with its reason.
	require.Nil(t, inspected.Computation)
	require.NoError(t, fixture.exe.ResumeSeries(ctx))
	require.Eventually(t, func() bool {
		inspected, err = fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id})
		return err == nil && inspected.Computation.GetError() != ""
	}, 10*time.Second, time.Millisecond)
	require.Contains(t, inspected.Computation.Error, "scratch directory is not configured")
	require.Equal(t, int64(2), inspected.Computation.Group, "only group 1 has both its parity shards on Media")
	require.Nil(t, inspected.Computation.RemainingMs)

	// Configured scratch directories report the series' bytes, zero for a missing directory.
	scratch := t.TempDir()
	data, parityDirectory := filepath.Join(scratch, "data"), filepath.Join(scratch, "parity")
	fixture.serve(t, executor.Paths{Work: t.TempDir(), DataShardScratch: data, ParityShardScratch: parityDirectory})
	seriesData := filepath.Join(data, fmt.Sprintf("series-%d", series.Id))
	require.NoError(t, os.MkdirAll(filepath.Join(seriesData, "group-3"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seriesData, "group-3", "1"), make([]byte, 300), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(seriesData, "2"), make([]byte, 20), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(data, "series-other"), make([]byte, 7), 0o644))
	inspected, err = fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id})
	require.NoError(t, err)
	require.Equal(t, int64(320), inspected.GetDataShardScratchBytes())
	require.NotNil(t, inspected.ParityShardScratchBytes)
	require.Zero(t, inspected.GetParityShardScratchBytes())

	// Deleting one member keeps it lost; its parity shard no longer counts toward its group.
	deleted, err := fixture.media.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{second.ID}, Dryrun: true})
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted.LostMediaCount)
	require.Zero(t, deleted.MediaCount)
	deleted, err = fixture.media.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{second.ID}})
	require.NoError(t, err)
	require.Equal(t, int64(1), deleted.LostMediaCount)
	listed, err := fixture.media.List(ctx, (&entity.MediaIds{Ids: []int64{second.ID}}).Pack())
	require.NoError(t, err)
	require.True(t, listed.Media[0].Lost)
	inspected, err = fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id})
	require.NoError(t, err)
	require.Equal(t, uint32(1), inspected.Members[0].GetParityOnMedia())
	require.Equal(t, []uint32{0, 1, 1}, unhealthy(), "a lost member's parity shards are missing")
	require.DirExists(t, seriesData, "a partial deletion keeps the scratch files")

	// A series with members cannot be deleted; an unknown series is not found.
	_, err = fixture.media.DeleteSeries(ctx, &entity.DeleteSeriesRequest{Id: series.Id})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = fixture.media.DeleteSeries(ctx, &entity.DeleteSeriesRequest{Id: series.Id + 100})
	require.Equal(t, codes.NotFound, status.Code(err))
	_, err = fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: series.Id + 100})
	require.Equal(t, codes.NotFound, status.Code(err))

	// Selecting every member deletes them and the series' scratch directories; then the series goes.
	deleted, err = fixture.media.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{first.ID, second.ID, third.ID}, Dryrun: true})
	require.NoError(t, err)
	require.Equal(t, int64(3), deleted.MediaCount)
	require.DirExists(t, seriesData, "a dry run removes nothing")
	deleted, err = fixture.media.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{first.ID, second.ID, third.ID}})
	require.NoError(t, err)
	require.Equal(t, int64(3), deleted.MediaCount)
	require.Zero(t, deleted.LostMediaCount)
	require.NoDirExists(t, seriesData)
	require.FileExists(t, filepath.Join(data, "series-other"), "another series' scratch stays")
	_, err = fixture.media.DeleteSeries(ctx, &entity.DeleteSeriesRequest{Id: series.Id})
	require.NoError(t, err)
	listedSeries, err := fixture.media.ListSeries(ctx, &entity.ListSeriesRequest{})
	require.NoError(t, err)
	require.Empty(t, listedSeries.Series)
}

func TestInspectSeriesWithUnreadableScratch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	ctx := context.Background()
	fixture := newSeriesFixture(t)
	created, err := fixture.media.CreateSeries(ctx, &entity.CreateSeriesRequest{Name: "Archive", K: 2, M: 2, CapacityBytes: 4 << 30})
	require.NoError(t, err)
	fixture.member(t, created.Series.Id, 1)

	// The data-shard directory of the series refuses to be read; the parity-shard one holds nothing yet.
	fixture.serve(t, executor.Paths{Work: t.TempDir(), DataShardScratch: t.TempDir(), ParityShardScratch: t.TempDir()})
	unreadable, _ := fixture.exe.SeriesScratch(created.Series.Id)
	require.NoError(t, os.Mkdir(unreadable, 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(unreadable, 0o700)) })

	// The series and its members are still reported; only the bytes of that directory are unknown.
	inspected, err := fixture.media.InspectSeries(ctx, &entity.InspectSeriesRequest{Id: created.Series.Id})
	require.NoError(t, err)
	require.Len(t, inspected.Members, 1)
	require.Nil(t, inspected.DataShardScratchBytes)
	require.NotNil(t, inspected.ParityShardScratchBytes)
	require.Zero(t, *inspected.ParityShardScratchBytes)
}
