package library

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// newSeriesMember returns an unregistered Volume as member number of a series.
func newSeriesMember(seriesID, number int64, closing bool) *Media {
	profile := entity.NewVolumeProfile("", false)
	profile.Series = &entity.SeriesMemberProfile{Closing: closing}
	return &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("member-%d-%d", seriesID, number),
		Profile: profile, SeriesID: &seriesID, SeriesNumber: &number}
}

// carried returns the records of parity shards a new member carries, given as group and index, without
// the member's IDs.
func carried(shards ...[2]int) []*ParityShard {
	result := make([]*ParityShard, 0, len(shards))
	for _, shard := range shards {
		value := testParityShard(new(MediaSeries), new(Media), int64(shard[0]), shard[1])
		value.DataShards.DataShards[0].MediaId = 1
		result = append(result, value)
	}
	return result
}

func dataObject(path string, length int64) *entity.SeriesDataObject {
	return &entity.SeriesDataObject{Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/" + path}}, LengthBytes: length}
}

func TestSeriesMemberTransitions(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)
	const shard = 1 << 20

	// The first member starts with an empty data area, whatever facts the caller gives.
	member := newSeriesMember(series.ID, 1, false)
	member.Profile.Series.DataObjects = []*entity.SeriesDataObject{dataObject("0.tar.zst", 5)}
	first, err := lib.RegisterSeriesMember(ctx, member, nil)
	require.NoError(t, err)
	require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING, first.Profile.Series.WriteState)
	require.Empty(t, first.Profile.Series.DataObjects)

	// Each data object extends the data shards; one without bytes adds none.
	first, err = lib.RecordSeriesDataObject(ctx, first.ID, dataObject("1.tar.zst", 700), false)
	require.NoError(t, err)
	require.True(t, proto.Equal(&entity.SeriesMemberProfile{
		WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING, DataObjects: []*entity.SeriesDataObject{dataObject("1.tar.zst", 700)},
		DataShards: []*entity.SeriesDataShard{{Index: 1, Group: 1, ValidLengthBytes: 700}},
	}, first.Profile.Series))
	_, err = lib.RecordSeriesDataObject(ctx, first.ID, dataObject("2.tar.zst", 0), false)
	require.NoError(t, err)
	for name, object := range map[string]*entity.SeriesDataObject{
		"repeated place":           dataObject("1.tar.zst", 1),
		"beyond the data area":     dataObject("3.tar.zst", 2*shard-699),
		"negative length":          dataObject("3.tar.zst", -1),
		"place outside .yatm/data": {Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: "3.tar.zst"}}},
		"no object":                nil,
	} {
		_, err := lib.RecordSeriesDataObject(ctx, first.ID, object, true)
		require.ErrorIs(t, err, ErrInvalidSeries, name)
	}

	// The next member waits for the seal, which one transaction can record with the last data object.
	_, err = lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 2, false), carried([2]int{1, 1}))
	require.ErrorIs(t, err, ErrInvalidSeries)
	first, err = lib.RecordSeriesDataObject(ctx, first.ID, dataObject("3.tar.zst", 2*shard-700), true)
	require.NoError(t, err)
	require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, first.Profile.Series.WriteState)
	require.Len(t, first.Profile.Series.DataObjects, 3)
	require.True(t, proto.Equal(&entity.SeriesDataShard{Index: 1, Group: 1, ValidLengthBytes: shard}, first.Profile.Series.DataShards[0]))
	require.True(t, proto.Equal(&entity.SeriesDataShard{Index: 2, Group: 2, ValidLengthBytes: shard}, first.Profile.Series.DataShards[1]))
	stored, err := lib.GetMedia(ctx, first.ID)
	require.NoError(t, err)
	require.True(t, proto.Equal(first.Profile, stored.Profile))

	// Sealing again changes nothing, and a sealed member takes no data.
	again, err := lib.SealSeriesMember(ctx, first.ID)
	require.NoError(t, err)
	require.True(t, proto.Equal(first.Profile, again.Profile))
	_, err = lib.RecordSeriesDataObject(ctx, first.ID, dataObject("4.tar.zst", 0), false)
	require.ErrorIs(t, err, ErrInvalidSeries)

	// A member and its parity shards are recorded together or not at all.
	outsider, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "outside", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	for name, attempt := range map[string]func() (*Media, []*ParityShard){
		"used number":    func() (*Media, []*ParityShard) { return newSeriesMember(series.ID, 1, false), nil },
		"skipped number": func() (*Media, []*ParityShard) { return newSeriesMember(series.ID, 3, false), nil },
		"no series facts": func() (*Media, []*ParityShard) {
			m := newSeriesMember(series.ID, 2, false)
			m.Profile.Series = nil
			return m, nil
		},
		"no series number": func() (*Media, []*ParityShard) {
			m := newSeriesMember(series.ID, 2, false)
			m.SeriesNumber = nil
			return m, nil
		},
		"index above m": func() (*Media, []*ParityShard) {
			return newSeriesMember(series.ID, 2, false), carried([2]int{1, 1}, [2]int{1, 2})
		},
		"repeated shard": func() (*Media, []*ParityShard) {
			return newSeriesMember(series.ID, 2, false), carried([2]int{1, 1}, [2]int{1, 1})
		},
		"used identity": func() (*Media, []*ParityShard) {
			m := newSeriesMember(series.ID, 2, false)
			m.Identity = "outside"
			return m, nil
		},
	} {
		media, shards := attempt()
		_, err := lib.RegisterSeriesMember(ctx, media, shards)
		require.Error(t, err, name)
	}
	members, err := lib.ListSeriesMembers(ctx, series.ID)
	require.NoError(t, err)
	require.Len(t, members, 1)
	shards := carried([2]int{1, 1})
	second, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 2, false), shards)
	require.NoError(t, err)
	recorded, err := lib.ListParityShards(ctx, ParityShardFilter{SeriesID: series.ID})
	require.NoError(t, err)
	require.Len(t, recorded, 1)
	require.Equal(t, second.ID, recorded[0].MediaID)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, recorded[0].HealthStatus)
	require.NotZero(t, recorded[0].HealthDetail.GetCheckedAtNs())
	require.Equal(t, uint32(255), recorded[0].DataShards.DataShards[0].Coefficient)
	require.Zero(t, shards[0].ID, "the caller's records stay as given")

	// Only a data member of a series has a data area.
	_, err = lib.SealSeriesMember(ctx, outsider.ID)
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.SealSeriesMember(ctx, outsider.ID+100)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestSeriesMemberFactsSurviveConcurrentWriters(t *testing.T) {
	// The user marks a member lost while the Archive that writes it records its data object, each once first.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	for _, lostFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost first %t", lostFirst), func(t *testing.T) {
			series := createTestSeries(t, lib, 2, 1)
			member, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, false), nil)
			require.NoError(t, err)
			var markErr, recordErr error
			mark := func() { markErr = lib.MarkMediaLost(ctx, member.ID) }
			record := func() {
				_, recordErr = lib.RecordSeriesDataObject(ctx, member.ID, dataObject("1.tar.zst", 700), true)
			}
			first, second := record, mark
			if lostFirst {
				first, second = mark, record
			}

			// The second one runs once the first has read the member, and the first goes on when the second
			// has ended or waits for it.
			started, ended := false, make(chan struct{})
			const callback = "test:concurrent-writer"
			require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if _, writes := tx.Statement.ConnPool.(gorm.TxCommitter); !writes || tx.Statement.Table != "media" || started {
					return
				}
				started = true
				go func() {
					defer close(ended)
					second()
				}()
				select {
				case <-ended:
				case <-time.After(300 * time.Millisecond):
				}
			}))
			first()
			<-ended
			require.NoError(t, db.Callback().Query().Remove(callback))

			// Neither takes back what the other recorded: a lost member refuses the data object.
			require.NoError(t, markErr)
			stored, err := lib.GetMedia(ctx, member.ID)
			require.NoError(t, err)
			require.True(t, stored.Profile.Series.Lost)
			if recordErr != nil {
				require.ErrorIs(t, recordErr, ErrInvalidSeries)
				require.Empty(t, stored.Profile.Series.DataObjects)
				return
			}
			require.Len(t, stored.Profile.Series.DataObjects, 1)
			require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, stored.Profile.Series.WriteState)
		})
	}
}

func TestSeriesObjectsFollowEachOtherOnATape(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 2)
	place := func(file, offset uint64) *entity.SeriesPlace {
		return &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: file}, OffsetBytes: offset}
	}
	register := func(number int64, places ...*entity.SeriesPlace) (*Media, error) {
		member := newSeriesMember(series.ID, number, false)
		member.Kind, member.Identity = entity.MediaKind_MEDIA_KIND_TAPE, fmt.Sprintf("SER00%d", number)
		member.Profile = entity.NewTapeProfile(&entity.TarFormat{
			RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(524288),
		}, "key")
		member.Profile.Series = new(entity.SeriesMemberProfile)
		shards := carried([2]int{1, 2}, [2]int{2, 1})[:len(places)]
		for index, value := range places {
			shards[index].Place = value
		}
		return lib.RegisterSeriesMember(ctx, member, shards)
	}
	for number := int64(1); number <= 2; number++ {
		member, err := register(number)
		require.NoError(t, err)
		_, err = lib.SealSeriesMember(ctx, member.ID)
		require.NoError(t, err)
	}

	// Parity shards follow each other by Tape file and by offset; each payload here has 4096 bytes.
	for name, places := range map[string][]*entity.SeriesPlace{
		"same Tape file":  {place(1, 1000), place(1, 9000)},
		"earlier file":    {place(2, 1000), place(1, 9000)},
		"earlier offset":  {place(1, 9000), place(2, 1000)},
		"within the last": {place(1, 1000), place(2, 5095)},
		"no offset":       {place(1, 1000), place(2, 0)},
	} {
		_, err := register(3, places...)
		require.ErrorIs(t, err, ErrInvalidSeries, name)
	}
	member, err := register(3, place(1, 1000), place(2, 5096))
	require.NoError(t, err)

	// Data objects follow the parity area and each other, past a Tape file that has no record.
	record := func(value *entity.SeriesPlace, length int64) error {
		_, err := lib.RecordSeriesDataObject(ctx, member.ID, &entity.SeriesDataObject{Place: value, LengthBytes: length}, false)
		return err
	}
	require.ErrorIs(t, record(place(2, 9192), 100), ErrInvalidSeries)
	require.ErrorIs(t, record(place(3, 9191), 100), ErrInvalidSeries)
	require.NoError(t, record(place(3, 9192), 100))
	require.ErrorIs(t, record(place(3, 9292), 100), ErrInvalidSeries)
	require.ErrorIs(t, record(place(4, 9291), 100), ErrInvalidSeries)
	require.NoError(t, record(place(5, 50_000), 100))
	stored, err := lib.GetMedia(ctx, member.ID)
	require.NoError(t, err)
	pieces, err := stored.Profile.Series.DataAreaRange(90, 20)
	require.NoError(t, err)
	require.Len(t, pieces, 2)
	require.Equal(t, uint64(9192), pieces[0].Place.OffsetBytes)
	require.Equal(t, []int64{90, 10}, []int64{pieces[0].Offset, pieces[0].Length})
	require.Equal(t, uint64(50_000), pieces[1].Place.OffsetBytes)
	require.Equal(t, []int64{0, 10}, []int64{pieces[1].Offset, pieces[1].Length})
}

func TestCloseSeriesNeedsEveryParityShard(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 2)

	// A series without data members has nothing to close.
	_, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, true), nil)
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.CloseSeries(ctx, series.ID)
	require.ErrorIs(t, err, ErrInvalidSeries)

	// Its last data member is sealed first.
	first, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, false), nil)
	require.NoError(t, err)
	_, err = lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 2, true), carried([2]int{1, 1}, [2]int{2, 1}))
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.CloseSeries(ctx, series.ID)
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.SealSeriesMember(ctx, first.ID)
	require.NoError(t, err)

	// A closing Media is sealed from the start, and no data member follows it.
	closing, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 2, true), carried([2]int{1, 1}, [2]int{2, 1}))
	require.NoError(t, err)
	require.True(t, closing.Profile.Series.Closing)
	require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, closing.Profile.Series.WriteState)
	_, err = lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 3, false), nil)
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.SealSeriesMember(ctx, closing.ID)
	require.ErrorIs(t, err, ErrInvalidSeries)
	members, err := lib.ListSeriesMembers(ctx, series.ID)
	require.NoError(t, err)
	require.Equal(t, first.ID, LastDataMember(members).ID)
	require.Nil(t, LastDataMember(members[1:]))

	// The series closes once the closing Media hold every shard, and closing it again keeps the time.
	_, err = lib.CloseSeries(ctx, series.ID)
	require.ErrorIs(t, err, ErrInvalidSeries)
	_, err = lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 3, true), carried([2]int{1, 2}, [2]int{2, 2}))
	require.NoError(t, err)
	open, err := lib.ListOpenSeries(ctx)
	require.NoError(t, err)
	require.Len(t, open, 1)
	closed, err := lib.CloseSeries(ctx, series.ID)
	require.NoError(t, err)
	require.NotNil(t, closed.ClosedAtNS)
	again, err := lib.CloseSeries(ctx, series.ID)
	require.NoError(t, err)
	require.Equal(t, *closed.ClosedAtNS, *again.ClosedAtNS)
	open, err = lib.ListOpenSeries(ctx)
	require.NoError(t, err)
	require.Empty(t, open)
	_, err = lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 4, true), nil)
	require.ErrorIs(t, err, ErrInvalidSeries)
}

func TestDefaultSeries(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	register := func(series *MediaSeries, number, createdAt int64, closing bool) *Media {
		member := newSeriesMember(series.ID, number, closing)
		member.CreatedAtNS = createdAt
		media, err := lib.RegisterSeriesMember(ctx, member, nil)
		require.NoError(t, err)
		return media
	}
	requireDefault := func(want *MediaSeries, previous int64) {
		t.Helper()
		got, err := lib.DefaultSeries(ctx, previous)
		require.NoError(t, err)
		if want == nil {
			require.Nil(t, got)
			return
		}
		require.NotNil(t, got)
		require.Equal(t, want.ID, got.ID)
	}

	// Without a series that was written there is no default.
	createTestSeries(t, lib, 1, 1)
	requireDefault(nil, 0)

	// The first Media of a Job joins the open series written last, by its newest member or copy.
	older, newer := createTestSeries(t, lib, 2, 1), createTestSeries(t, lib, 2, 1)
	olderMember := register(older, 1, 100, false)
	newerMember := register(newer, 1, 200, false)
	requireDefault(newer, 0)
	require.NoError(t, db.Create(&Position{MediaID: olderMember.ID, Path: "d/", IsDir: true, WrittenAtNS: 900}).Error)
	requireDefault(newer, 0)
	require.NoError(t, db.Create(&Position{MediaID: olderMember.ID, Path: "f", Size: 1, WrittenAtNS: 300}).Error)
	requireDefault(older, 0)

	// Later Media follow the previous one, into its series or into none.
	outsider, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "outside", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	requireDefault(newer, newerMember.ID)
	requireDefault(nil, outsider.ID)
	requireDefault(nil, outsider.ID+100)

	// A series with a closing Media takes no data member, and a closed one neither.
	_, err = lib.SealSeriesMember(ctx, olderMember.ID)
	require.NoError(t, err)
	register(older, 2, 400, true)
	requireDefault(newer, 0)
	requireDefault(nil, olderMember.ID)
	require.NoError(t, db.Model(newer).Update("closed_at_ns", 1).Error)
	requireDefault(nil, 0)
	requireDefault(nil, newerMember.ID)
}

func TestCommitMediaIgnoresChangedSeriesFacts(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)
	registered, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, false), nil)
	require.NoError(t, err)

	// A publication interrupted before its caller learned the ID finds its member although a data object
	// was recorded meanwhile; the publication leaves the series facts alone.
	file := &MediaFile{Path: "f", Size: 4, Hash: bytes.Repeat([]byte{1}, 32), Mode: 0o644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0)}
	source := func(_ context.Context, emit func(*MediaFile) error) error { return emit(file) }
	_, err = lib.CommitMedia(ctx, registered, source)
	require.NoError(t, err)
	changed, err := lib.RecordSeriesDataObject(ctx, registered.ID, dataObject("1.tar.zst", 700), true)
	require.NoError(t, err)
	repeated := *registered
	repeated.ID = 0
	committed, err := lib.CommitMedia(ctx, &repeated, source)
	require.NoError(t, err)
	require.Equal(t, registered.ID, committed.ID)
	stored, err := lib.GetMedia(ctx, registered.ID)
	require.NoError(t, err)
	require.True(t, proto.Equal(changed.Profile, stored.Profile))
	require.Equal(t, int64(4), stored.WrittenBytes)

	// Any other difference in the profile is another Media.
	repeated.ID, repeated.Profile = 0, proto.Clone(registered.Profile).(*entity.MediaProfile)
	repeated.Profile.SerialNumber = "other"
	_, err = lib.CommitMedia(ctx, &repeated, source)
	require.ErrorContains(t, err, "already registered")
}

func TestLostMemberKeepsNoHealthyCopies(t *testing.T) {
	// The Archive has recorded its data object and publishes two files, a batch for each, while the user
	// deletes the member.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const callback = "test:lost-member"
	for name, publish := range map[string]func(t *testing.T, lose func(), commit func(between func()) error){
		"before the publication": func(t *testing.T, lose func(), commit func(func()) error) {
			lose()
			require.ErrorIs(t, commit(func() {}), ErrInvalidSeries)
		},
		"between two batches": func(t *testing.T, lose func(), commit func(func()) error) {
			require.ErrorIs(t, commit(lose), ErrInvalidSeries)
		},
		"after its copies were listed": func(t *testing.T, lose func(), commit func(func()) error) {
			published := false
			require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table == "positions" && !published {
					published = true
					require.ErrorIs(t, commit(func() {}), ErrInvalidSeries)
				}
			}))
			lose()
			require.NoError(t, db.Callback().Query().Remove(callback))
			require.True(t, published)
		},
	} {
		t.Run(name, func(t *testing.T) {
			series := createTestSeries(t, lib, 2, 1)
			member, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, false), nil)
			require.NoError(t, err)
			member, err = lib.RecordSeriesDataObject(ctx, member.ID, dataObject("1.tar.zst", 700), false)
			require.NoError(t, err)
			publish(t, func() { require.NoError(t, lib.MarkMediaLost(ctx, member.ID)) }, func(between func()) error {
				_, err := lib.commitMedia(ctx, member, func(_ context.Context, emit func(*MediaFile) error) error {
					for index, path := range []string{"a", "b"} {
						if index > 0 {
							between()
						}
						if err := emit(&MediaFile{Path: path, Size: 4, Hash: bytes.Repeat([]byte{1}, 32), Mode: 0o644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0)}); err != nil {
							return err
						}
					}
					return nil
				}, 1)
				return err
			})

			stored, err := lib.GetMedia(ctx, member.ID)
			require.NoError(t, err)
			require.True(t, stored.Profile.Series.Lost)
			copies, err := lib.ListMediaFilePositions(ctx, member.ID, "", 10)
			require.NoError(t, err)
			for _, copy := range copies {
				require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, copy.HealthStatus, copy.Path)
			}
		})
	}
}

func TestMarkingAMemberLostContinuesAfterAnInterruption(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)
	first := createSeriesVolume(t, lib, series.ID, 1)
	_, err := lib.SealSeriesMember(ctx, first.ID)
	require.NoError(t, err)
	member, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 2, false), carried([2]int{1, 1}))
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: member.ID, Path: "f", Size: 1}).Error)
	state := func() (lost bool, copies, shard entity.PositionHealth) {
		stored, err := lib.GetMedia(ctx, member.ID)
		require.NoError(t, err)
		positions, err := lib.ListMediaFilePositions(ctx, member.ID, "", 10)
		require.NoError(t, err)
		shards, err := lib.ListParityShards(ctx, ParityShardFilter{MediaID: member.ID})
		require.NoError(t, err)
		return stored.Profile.Series.Lost, positions[0].HealthStatus, shards[0].HealthStatus
	}

	// The loss is recorded before the copies and the parity shards follow, so whatever interrupts them
	// leaves a member that takes no data.
	const callback = "test:interrupt"
	healthy, missing := entity.PositionHealth_POSITION_HEALTH_HEALTHY, entity.PositionHealth_POSITION_HEALTH_MISSING
	for _, test := range []struct {
		table         string
		copies, shard entity.PositionHealth
	}{{"positions", healthy, healthy}, {"parity_shards", missing, healthy}} {
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table == test.table {
				_ = tx.AddError(context.Canceled)
			}
		}))
		require.ErrorIs(t, lib.MarkMediaLost(ctx, member.ID), context.Canceled)
		require.NoError(t, db.Callback().Update().Remove(callback))
		lost, copies, shard := state()
		require.True(t, lost, test.table)
		require.Equal(t, test.copies, copies, test.table)
		require.Equal(t, test.shard, shard, test.table)
		_, err := lib.RecordSeriesDataObject(ctx, member.ID, dataObject("1.tar.zst", 1), false)
		require.ErrorIs(t, err, ErrInvalidSeries)
	}

	// Deleting it again does the rest.
	result, err := lib.DeleteMedia(ctx, false, member.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, result.Lost)
	lost, copies, shard := state()
	require.True(t, lost)
	require.Equal(t, missing, copies)
	require.Equal(t, missing, shard)
}

func TestMediaImportAcceptsChangedSeriesFacts(t *testing.T) {
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	series := createTestSeries(t, lib, 2, 1)
	member, err := lib.RegisterSeriesMember(ctx, newSeriesMember(series.ID, 1, false), nil)
	require.NoError(t, err)
	require.NoError(t, lib.db.Create(&Position{MediaID: member.ID, Path: "f", Size: 1}).Error)
	var snapshot bytes.Buffer
	require.NoError(t, lib.Export(ctx, &snapshot, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))

	// The member that owns a retained copy was written and sealed since the export; it is still the same
	// Media.
	_, err = lib.RecordSeriesDataObject(ctx, member.ID, dataObject("1.tar.zst", 700), true)
	require.NoError(t, err)
	require.NoError(t, lib.Import(ctx, bytes.NewReader(snapshot.Bytes()), false))
	imported, err := lib.GetMedia(ctx, member.ID)
	require.NoError(t, err)
	require.True(t, proto.Equal(member.Profile, imported.Profile))
}
