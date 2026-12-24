package library

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func createTestSeries(t *testing.T, lib *Library, k, m int) *MediaSeries {
	t.Helper()
	series, err := lib.CreateSeries(context.Background(), &MediaSeries{
		Name: fmt.Sprintf("%d+%d", k, m), StoredParams: &entity.SeriesParams{K: uint32(k), M: uint32(m), ShardSizeBytes: 1 << 20,
			Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256},
	})
	require.NoError(t, err)
	return series
}

// seriesMemberProfile returns a sealed member's series facts holding one data object and its first
// data shard, which belongs to the member's first parity group.
func seriesMemberProfile(number int64) *entity.SeriesMemberProfile {
	return &entity.SeriesMemberProfile{
		WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED,
		DataObjects: []*entity.SeriesDataObject{{
			Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/1.tar.zst"}}, LengthBytes: 4096,
		}},
		DataShards: []*entity.SeriesDataShard{{Index: 1, Group: number, ValidLengthBytes: 4096}},
	}
}

func createSeriesVolume(t *testing.T, lib *Library, seriesID, number int64) *Media {
	t.Helper()
	profile := entity.NewVolumeProfile("", false)
	profile.Series = seriesMemberProfile(number)
	media, err := lib.CreateMedia(context.Background(), &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("series-%d-member-%d", seriesID, number),
		Profile: profile, SeriesID: &seriesID, SeriesNumber: &number,
	})
	require.NoError(t, err)
	return media
}

func testParityShard(series *MediaSeries, holder *Media, group int64, index int) *ParityShard {
	sum := sha256.Sum256([]byte("parity"))
	return &ParityShard{
		SeriesID: series.ID, GroupNumber: group, ShardIndex: index, MediaID: holder.ID,
		Place:        &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: fmt.Sprintf(".yatm/parity/%d-%d.tar.zst", group, index)}},
		PayloadBytes: 4096, SHA256: sum[:],
		DataShards: &entity.ParityGroupData{DataShards: []*entity.GroupDataShard{
			{MediaId: holder.ID, SeriesNumber: 1, Index: 1, ValidLengthBytes: 4096, Coefficient: 255},
		}},
	}
}

// recordParityShard records a parity shard by itself, under the checks a member's registration makes.
func recordParityShard(ctx context.Context, lib *Library, value *ParityShard) (*ParityShard, error) {
	series, err := lib.GetSeries(ctx, value.SeriesID)
	if err != nil {
		return nil, err
	}
	holder, err := lib.GetMedia(ctx, value.MediaID)
	if err != nil {
		return nil, err
	}
	if err := checkParityShard(series, holder, value); err != nil {
		return nil, err
	}
	return value, lib.db.WithContext(ctx).Create(value).Error
}

func TestCreateSeriesValidatesItsParameters(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	valid := func() *MediaSeries {
		return &MediaSeries{Name: "  Archive 2027  ", StoredParams: &entity.SeriesParams{
			K: 4, M: 2, ShardSizeBytes: 1 << 20, Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256,
		}}
	}

	// The boundary values are accepted and the name is trimmed; a new series is open.
	for _, shards := range [][2]uint32{{1, 1}, {255, 1}, {1, 255}, {4, 2}} {
		value := valid()
		value.StoredParams.K, value.StoredParams.M = shards[0], shards[1]
		created, err := lib.CreateSeries(ctx, value)
		require.NoError(t, err, shards)
		require.Equal(t, "Archive 2027", created.Name)
		require.NotZero(t, created.CreatedAtNS)
		require.Nil(t, created.ClosedAtNS)
	}

	// Out-of-range parameters, an empty name and an unknown code are refused.
	for name, change := range map[string]func(*MediaSeries){
		"zero k":          func(value *MediaSeries) { value.StoredParams.K = 0 },
		"zero m":          func(value *MediaSeries) { value.StoredParams.M = 0 },
		"k + m above 256": func(value *MediaSeries) { value.StoredParams.K, value.StoredParams.M = 200, 57 },
		"zero shard size": func(value *MediaSeries) { value.StoredParams.ShardSizeBytes = 0 },
		"empty name":      func(value *MediaSeries) { value.Name = " " },
		"long name":       func(value *MediaSeries) { value.Name = strings.Repeat("n", 257) },
		"no code":         func(value *MediaSeries) { value.StoredParams.Code = entity.SeriesCode_SERIES_CODE_UNSPECIFIED },
	} {
		value := valid()
		change(value)
		_, err := lib.CreateSeries(ctx, value)
		require.ErrorIs(t, err, ErrInvalidSeries, name)
	}
}

func TestSeriesMembersAndParityShards(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)

	// Members list by series number, and a series number is unique within its series.
	second := createSeriesVolume(t, lib, series.ID, 2)
	first := createSeriesVolume(t, lib, series.ID, 1)
	members, err := lib.ListSeriesMembers(ctx, series.ID)
	require.NoError(t, err)
	require.Equal(t, []int64{first.ID, second.ID}, []int64{members[0].ID, members[1].ID})
	require.True(t, proto.Equal(seriesMemberProfile(1), members[0].Profile.GetSeries()))
	number := int64(2)
	duplicate := &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "duplicate-number",
		Profile: entity.NewVolumeProfile("", false), SeriesID: &series.ID, SeriesNumber: &number}
	duplicate.Profile.Series = seriesMemberProfile(2)
	_, err = lib.CreateMedia(ctx, duplicate)
	require.Error(t, err)

	// A member needs its series, series number and series facts together, and valid facts.
	for name, change := range map[string]func(*Media){
		"facts without series": func(value *Media) { value.SeriesID, value.SeriesNumber = nil, nil },
		"series without facts": func(value *Media) { value.Profile.Series = nil },
		"series number zero":   func(value *Media) { zero := int64(0); value.SeriesNumber = &zero },
		"no write state": func(value *Media) {
			value.Profile.Series.WriteState = entity.SeriesWriteState_SERIES_WRITE_STATE_UNSPECIFIED
		},
		"closing with data": func(value *Media) { value.Profile.Series.Closing = true },
		"data outside .yatm/data/": func(value *Media) {
			value.Profile.Series.DataObjects[0].Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: "data/1.tar"}}
		},
		"offset of a path": func(value *Media) { value.Profile.Series.DataObjects[0].Place.OffsetBytes = 1 },
		"repeated path": func(value *Media) {
			value.Profile.Series.DataObjects = append(value.Profile.Series.DataObjects, value.Profile.Series.DataObjects[0])
		},
		"Tape file on a Volume": func(value *Media) {
			value.Profile.Series.DataObjects[0].Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 1}}
		},
		"repeated data shard": func(value *Media) {
			value.Profile.Series.DataShards = append(value.Profile.Series.DataShards, value.Profile.Series.DataShards[0])
		},
	} {
		number := int64(9)
		value := &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "invalid-member",
			Profile: entity.NewVolumeProfile("", false), SeriesID: &series.ID, SeriesNumber: &number}
		value.Profile.Series = seriesMemberProfile(9)
		change(value)
		_, err := lib.CreateMedia(ctx, value)
		require.ErrorIs(t, err, ErrInvalidSeries, name)
	}

	// A tar Tape member places its data objects by Tape file.
	tapeNumber := int64(3)
	tape := &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "SER003", SeriesID: &series.ID, SeriesNumber: &tapeNumber,
		Profile: entity.NewTapeProfile(&entity.TarFormat{
			RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(524288),
		}, "key")}
	tape.Profile.Series = seriesMemberProfile(3)
	_, err = lib.CreateMedia(ctx, tape)
	require.ErrorIs(t, err, ErrInvalidSeries)
	tape.Profile.Series.DataObjects[0].Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 2}}
	tape, err = lib.CreateMedia(ctx, tape)
	require.NoError(t, err)

	// A parity shard is recorded on a member of its series, healthy, once per group and index.
	recorded, err := recordParityShard(ctx, lib, testParityShard(series, second, 1, 1))
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, recorded.HealthStatus)
	require.NotZero(t, recorded.HealthDetail.GetCheckedAtNs())
	_, err = recordParityShard(ctx, lib, testParityShard(series, second, 1, 1))
	require.Error(t, err)
	tapeShard := testParityShard(series, tape, 2, 1)
	_, err = recordParityShard(ctx, lib, tapeShard)
	require.ErrorIs(t, err, ErrInvalidSeries, "a tar Tape holds a parity shard in a Tape file")
	tapeShard.Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 1}}
	_, err = recordParityShard(ctx, lib, tapeShard)
	require.NoError(t, err)

	// Shards beyond the series parameters or on Media outside the series are refused.
	other := createTestSeries(t, lib, 1, 1)
	outsider := createSeriesVolume(t, lib, other.ID, 1)
	for name, shard := range map[string]*ParityShard{
		"index above m":   testParityShard(series, second, 3, 2),
		"payload above S": func() *ParityShard { s := testParityShard(series, second, 4, 1); s.PayloadBytes = 2 << 20; return s }(),
		"no SHA-256":      func() *ParityShard { s := testParityShard(series, second, 4, 1); s.SHA256 = nil; return s }(),
		"outside .yatm/parity/": func() *ParityShard {
			s := testParityShard(series, second, 4, 1)
			s.Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/4-1.tar.zst"}}
			return s
		}(),
		"another series' member": testParityShard(series, outsider, 4, 1),
		"no coefficient": func() *ParityShard {
			s := testParityShard(series, second, 4, 1)
			s.DataShards.DataShards[0].Coefficient = 0
			return s
		}(),
		"coefficient above 255": func() *ParityShard {
			s := testParityShard(series, second, 4, 1)
			s.DataShards.DataShards[0].Coefficient = 256
			return s
		}(),
	} {
		_, err := recordParityShard(ctx, lib, shard)
		require.ErrorIs(t, err, ErrInvalidSeries, name)
	}

	// Listing selects by series, group and holding Media.
	listed, err := lib.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID})
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.Equal(t, []int64{1, 2}, []int64{listed[0].GroupNumber, listed[1].GroupNumber})
	group := int64(2)
	listed, err = lib.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID, Group: &group})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, tape.ID, listed[0].MediaID)
	listed, err = lib.ListParityShards(ctx, ParityShardFilter{MediaID: second.ID})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.True(t, proto.Equal(recorded.DataShards, listed[0].DataShards))
	_, err = lib.ListParityShards(ctx, ParityShardFilter{})
	require.ErrorIs(t, err, ErrInvalidSeries)

	// A check records its health, time and Job; a pending difference is not a parity shard health.
	require.NoError(t, lib.SetParityShardHealth(ctx, recorded.ID, entity.PositionHealth_POSITION_HEALTH_DAMAGED, 42, 7))
	listed, err = lib.ListParityShards(ctx, ParityShardFilter{MediaID: second.ID})
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, listed[0].HealthStatus)
	require.Equal(t, int64(42), listed[0].HealthDetail.GetCheckedAtNs())
	require.Equal(t, int64(7), listed[0].HealthDetail.GetJobId())
	require.ErrorIs(t, lib.SetParityShardHealth(ctx, recorded.ID, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, 43, 7), ErrInvalidSeries)
	require.ErrorIs(t, lib.SetParityShardHealth(ctx, recorded.ID+100, entity.PositionHealth_POSITION_HEALTH_HEALTHY, 43, 7), gorm.ErrRecordNotFound)

	// A series with members cannot be deleted; an empty one can, and then it is gone.
	removed := 0
	require.ErrorIs(t, lib.DeleteSeries(ctx, series.ID, func(int64) error { removed++; return nil }), ErrSeriesHasMembers)
	require.Zero(t, removed, "a refused deletion removes no scratch")
	empty := createTestSeries(t, lib, 3, 1)
	require.NoError(t, lib.DeleteSeries(ctx, empty.ID, func(id int64) error { require.Equal(t, empty.ID, id); removed++; return nil }))
	require.Equal(t, 1, removed)
	_, err = lib.GetSeries(ctx, empty.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.ErrorIs(t, lib.DeleteSeries(ctx, empty.ID, nil), gorm.ErrRecordNotFound)
}

func TestListSeriesPageSearchesNewestFirst(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	var ids []int64
	for _, name := range []string{"Photos 100%", "Other", "photos 2027", "PHOTOS archive"} {
		series, err := lib.CreateSeries(ctx, &MediaSeries{Name: name, StoredParams: &entity.SeriesParams{K: 4, M: 2, ShardSizeBytes: 1 << 20,
			Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}})
		require.NoError(t, err)
		ids = append(ids, series.ID)
	}

	// A literal, case-insensitive name query pages newest first by before_id.
	limit := int64(2)
	page, more, err := lib.ListSeriesPage(ctx, "photos", false, &limit, nil)
	require.NoError(t, err)
	require.True(t, more)
	require.Equal(t, []int64{ids[3], ids[2]}, []int64{page[0].ID, page[1].ID})
	page, more, err = lib.ListSeriesPage(ctx, "photos", false, &limit, &page[1].ID)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, page, 1)
	require.Equal(t, ids[0], page[0].ID)
	page, _, err = lib.ListSeriesPage(ctx, "100%", false, nil, nil)
	require.NoError(t, err)
	require.Len(t, page, 1)

	// Closed series leave the list on request.
	require.NoError(t, lib.db.Model(&MediaSeries{}).Where("id = ?", ids[2]).Update("closed_at_ns", 5).Error)
	page, _, err = lib.ListSeriesPage(ctx, "photos", true, nil, nil)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.Equal(t, []int64{ids[3], ids[0]}, []int64{page[0].ID, page[1].ID})

	// Invalid bounds are page errors.
	zero := int64(0)
	_, _, err = lib.ListSeriesPage(ctx, "", false, &zero, nil)
	require.ErrorIs(t, err, ErrInvalidPage)
	_, _, err = lib.ListSeriesPage(ctx, "", false, nil, &zero)
	require.ErrorIs(t, err, ErrInvalidPage)
}

func TestDeleteMediaKeepsPartlySelectedSeriesMembersLost(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)
	members := []*Media{createSeriesVolume(t, lib, series.ID, 1), createSeriesVolume(t, lib, series.ID, 2), createSeriesVolume(t, lib, series.ID, 3)}
	outsider, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "outside-a-series", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	signature := positionSignature(t, bytes.Repeat([]byte{1}, 32), 4)
	for _, media := range append(members, outsider) {
		require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "d/", IsDir: true}).Error)
		require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "d/f", Size: 4, Signature: signature}).Error)
	}
	_, err = recordParityShard(ctx, lib, testParityShard(series, members[1], 1, 1))
	require.NoError(t, err)
	_, err = recordParityShard(ctx, lib, testParityShard(series, members[2], 2, 1))
	require.NoError(t, err)

	// A dry run reports the outsider's deletion and the member it would mark lost, changing nothing.
	report, err := lib.DeleteMedia(ctx, true, members[1].ID, outsider.ID)
	require.NoError(t, err)
	require.Equal(t, &MediaDeleteResult{Media: 1, Positions: 2, Lost: 1}, report)
	whole, err := lib.WhollySelectedSeries(ctx, members[1].ID, outsider.ID)
	require.NoError(t, err)
	require.Empty(t, whole)
	stored, err := lib.GetMedia(ctx, members[1].ID)
	require.NoError(t, err)
	require.False(t, stored.Profile.GetSeries().GetLost())

	// The partly selected member stays registered and lost, with its copies and parity shard missing;
	// its directory index and the outsider's deletion are as before.
	result, err := lib.DeleteMedia(ctx, false, members[1].ID, outsider.ID)
	require.NoError(t, err)
	require.Equal(t, &MediaDeleteResult{Media: 1, Positions: 2, Lost: 1}, result)
	stored, err = lib.GetMedia(ctx, members[1].ID)
	require.NoError(t, err)
	require.True(t, stored.Profile.GetSeries().GetLost())
	require.Len(t, stored.Profile.GetSeries().GetDataObjects(), 1, "the other series facts stay")
	var copies []*Position
	require.NoError(t, db.Where("media_id = ?", members[1].ID).Order("path").Find(&copies).Error)
	require.Len(t, copies, 2)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, copies[0].HealthStatus, "a directory has no health")
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, copies[1].HealthStatus)
	require.NotZero(t, copies[1].HealthDetail.GetCheckedAtNs())
	shards, err := lib.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID})
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, shards[0].HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, shards[1].HealthStatus)
	counted, err := lib.ContentMedia(ctx, [][]byte{signature})
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{members[0].ID, members[2].ID}, counted[string(signature)], "a lost member's copies are no Restore candidates")
	_, err = lib.GetMedia(ctx, outsider.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	require.ErrorIs(t, lib.MarkMediaLost(ctx, members[0].ID+100), gorm.ErrRecordNotFound)

	// Finding it again takes back only the mark; each copy and parity shard waits for its own check.
	require.NoError(t, lib.MarkMediaFound(ctx, members[1].ID))
	found, err := lib.GetMedia(ctx, members[1].ID)
	require.NoError(t, err)
	stored.Profile.Series.Lost = false
	require.True(t, proto.Equal(stored.Profile, found.Profile))
	counted, err = lib.ContentMedia(ctx, [][]byte{signature})
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{members[0].ID, members[2].ID}, counted[string(signature)])
	plain, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "plain", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.ErrorIs(t, lib.MarkMediaFound(ctx, plain.ID), ErrInvalidSeries)
	require.NoError(t, lib.MarkMediaLost(ctx, members[1].ID))

	// Selecting every member, the lost one included, deletes them with the series' parity shards; the
	// series stays and can then be deleted.
	ids := []int64{members[0].ID, members[1].ID, members[2].ID}
	whole, err = lib.WhollySelectedSeries(ctx, ids...)
	require.NoError(t, err)
	require.Equal(t, []int64{series.ID}, whole)
	report, err = lib.DeleteMedia(ctx, true, ids...)
	require.NoError(t, err)
	require.Equal(t, &MediaDeleteResult{Media: 3, Positions: 6}, report)
	result, err = lib.DeleteMedia(ctx, false, ids...)
	require.NoError(t, err)
	require.Equal(t, &MediaDeleteResult{Media: 3, Positions: 6}, result)
	remaining, err := lib.ListSeriesMembers(ctx, series.ID)
	require.NoError(t, err)
	require.Empty(t, remaining)
	shards, err = lib.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID})
	require.NoError(t, err)
	require.Empty(t, shards)
	require.NoError(t, lib.DeleteSeries(ctx, series.ID, nil))
}

func TestLibraryJSONLCarriesMediaSeries(t *testing.T) {
	// Seed a series with a lost member, a writing tar Tape member and a checked parity shard.
	ctx := context.Background()
	source := newJSONLTestLibrary(t)
	target := newJSONLTestLibrary(t)
	series := createTestSeries(t, source, 2, 1)
	closed := int64(1234)
	require.NoError(t, source.db.Model(series).Update("closed_at_ns", closed).Error)
	first := createSeriesVolume(t, source, series.ID, 1)
	number := int64(2)
	tape, err := source.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "SER002", SeriesID: &series.ID, SeriesNumber: &number,
		Profile: entity.NewTapeProfile(&entity.TarFormat{
			RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(524288),
		}, "key")})
	require.Error(t, err, "a member needs its series facts")
	tapeProfile := entity.NewTapeProfile(&entity.TarFormat{
		RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(524288),
	}, "key")
	tapeProfile.Series = &entity.SeriesMemberProfile{
		WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING,
		DataObjects: []*entity.SeriesDataObject{
			{Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 2}, OffsetBytes: 8192}, LengthBytes: 10240},
			{Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 4}, OffsetBytes: 1 << 40}, LengthBytes: 0},
		},
		DataShards: []*entity.SeriesDataShard{{Index: 1, Group: 2, ValidLengthBytes: 10240}},
	}
	tape, err = source.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "SER002", SeriesID: &series.ID, SeriesNumber: &number, Profile: tapeProfile})
	require.NoError(t, err)
	shard := testParityShard(series, tape, 1, 1)
	shard.Place = &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 1}, OffsetBytes: 1024}
	shard, err = recordParityShard(ctx, source, shard)
	require.NoError(t, err)
	require.NoError(t, source.SetParityShardHealth(ctx, shard.ID, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, 99, 5))
	require.NoError(t, source.MarkMediaLost(ctx, first.ID))

	// The Media group carries the series and parity shard records with the members' columns and facts.
	var snapshot bytes.Buffer
	require.NoError(t, source.Export(ctx, &snapshot, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))
	require.Contains(t, snapshot.String(), `"entities":["media_series","media","parity_shard"]`)
	require.NoError(t, target.Import(ctx, bytes.NewReader(snapshot.Bytes()), false))
	imported, err := target.GetSeries(ctx, series.ID)
	require.NoError(t, err)
	stored, err := source.GetSeries(ctx, series.ID)
	require.NoError(t, err)
	require.Equal(t, stored, imported)
	require.Equal(t, closed, *imported.ClosedAtNS)
	members, err := target.ListSeriesMembers(ctx, series.ID)
	require.NoError(t, err)
	require.Len(t, members, 2)
	require.Equal(t, int64(1), *members[0].SeriesNumber)
	require.True(t, members[0].Profile.GetSeries().GetLost())
	require.True(t, proto.Equal(tapeProfile, members[1].Profile))
	shards, err := target.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID})
	require.NoError(t, err)
	require.Len(t, shards, 1)
	require.Equal(t, shard.SHA256, shards[0].SHA256)
	require.True(t, proto.Equal(shard.Place, shards[0].Place))
	require.True(t, proto.Equal(shard.DataShards, shards[0].DataShards))
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, shards[0].HealthStatus)
	require.Equal(t, int64(99), shards[0].HealthDetail.GetCheckedAtNs())
	require.Zero(t, shards[0].HealthDetail.GetJobId(), "installation-local Job links do not survive import")

	// Broken series relationships roll the import back.
	header := func(entities string) string {
		return `{"type":"header","format":"yatm-library-backup","version":1,"entities":[` + entities + "]}\n"
	}
	seriesRecord := `{"type":"media_series","data":{"id":5,"name":"s",` +
		`"params":{"k":2,"m":1,"shard_size_bytes":"1048576","code":"SERIES_CODE_CAUCHY_REED_SOLOMON_GF256"},"created_at_ns":"1"}}` + "\n"
	member := `{"type":"media","data":{"id":8,"kind":2,"identity":"member","profile":{"volume":{},"series":{"write_state":"SERIES_WRITE_STATE_SEALED"}},"created_at_ns":"1","series_id":%d,"series_number":1}}` + "\n"
	parity := `{"type":"parity_shard","data":{"id":3,"series_id":5,"group_number":1,"shard_index":1,"media_id":%d,"place":{"path":".yatm/parity/1-1.tar.zst"},"payload_bytes":1,"sha256":"` +
		strings.Repeat("A", 43) + `="}}` + "\n"
	for name, body := range map[string]string{
		"parity shards without series":  header(`"media","parity_shard"`),
		"series without Media":          header(`"media_series"`),
		"member of a missing series":    header(`"media_series","media"`) + seriesRecord + fmt.Sprintf(member, 6),
		"parity shard on a non-member":  header(`"media_series","media","parity_shard"`) + seriesRecord + fmt.Sprintf(member, 5) + fmt.Sprintf(parity, 9),
		"parity shard with a short sum": header(`"media_series","media","parity_shard"`) + seriesRecord + fmt.Sprintf(member, 5) + strings.Replace(fmt.Sprintf(parity, 8), strings.Repeat("A", 43)+"=", "AAAA", 1),
	} {
		err := target.Import(ctx, strings.NewReader(body+`{"type":"end"}`+"\n"), false)
		require.Error(t, err, name)
		_, err = target.GetSeries(ctx, series.ID)
		require.NoError(t, err, name)
	}
	valid := header(`"media_series","media","parity_shard"`) + seriesRecord + fmt.Sprintf(member, 5) + fmt.Sprintf(parity, 8) + `{"type":"end"}` + "\n"
	require.NoError(t, target.Import(ctx, strings.NewReader(valid), false))
	_, err = target.GetSeries(ctx, series.ID)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound, "the Media group replaces the series")
}
