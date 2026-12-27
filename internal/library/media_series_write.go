package library

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// RegisterSeriesMember records a Media whose parity area is written as the next member of its open
// series, together with the parity shards it holds, which need no series and Media IDs yet. One
// transaction holds both, because a member without its parity shards would leave them local and
// unwritten for ever. shards are in parity-area order. The member starts with an empty data area; a
// closing Media, which profile.series marks, has none and is sealed at once. The series' last data
// member must be sealed first.
func (l *Library) RegisterSeriesMember(ctx context.Context, member *Media, shards []*ParityShard) (*Media, error) {
	// A member starts with only its write state and whether it is a closing Media.
	if member == nil || member.Profile.GetSeries() == nil {
		return nil, fmt.Errorf("%w, a member needs its series facts", ErrInvalidSeries)
	}
	registered := *member
	registered.Profile = proto.Clone(member.Profile).(*entity.MediaProfile)
	facts := &entity.SeriesMemberProfile{WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING, Closing: member.Profile.Series.Closing}
	if facts.Closing {
		facts.WriteState = entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED
	}
	registered.Profile.Series = facts
	if err := validateMedia(&registered); err != nil {
		return nil, err
	}
	if registered.CreatedAtNS == 0 {
		registered.CreatedAtNS = time.Now().UnixNano()
	}

	var created *Media
	if err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		// Only the next series number of an open series is free.
		series, members, err := readSeries(tx, *registered.SeriesID)
		if err != nil {
			return err
		}
		if err := checkNextMember(series, members, *registered.SeriesNumber, facts.Closing); err != nil {
			return err
		}

		// Each attempt inserts its own copies, so a repeated transaction reuses no assigned ID.
		value := registered
		if err := tx.Create(&value).Error; err != nil {
			return fmt.Errorf("register Media series member failed, series_id=%d series_number=%d identity=%q, %w",
				series.ID, *value.SeriesNumber, value.Identity, err)
		}
		for index, shard := range shards {
			row := *shard
			row.SeriesID, row.MediaID = series.ID, value.ID
			if err := checkParityShard(series, &value, &row); err != nil {
				return err
			}
			if index > 0 {
				previous := shards[index-1]
				if err := checkSeriesPlaceOrder(previous.Place, previous.PayloadBytes, row.Place); err != nil {
					return err
				}
			}
			if err := tx.Create(&row).Error; err != nil {
				return fmt.Errorf("register parity shard failed, series_id=%d group=%d index=%d, %w",
					series.ID, row.GroupNumber, row.ShardIndex, err)
			}
		}
		created = &value
		return nil
	}); err != nil {
		return nil, err
	}
	return created, nil
}

// RecordSeriesDataObject appends one finished data object to a writing member's data area with the
// valid lengths its data shards then have, and seals the member when seal is set. Record it before the
// object's files are published: a data object without files is harmless, while files outside the
// recorded data area would have no parity.
func (l *Library) RecordSeriesDataObject(ctx context.Context, mediaID int64, object *entity.SeriesDataObject, seal bool) (*Media, error) {
	// The data area lies behind the parity area, which the member's registration recorded for good.
	shards, err := l.ListParityShards(ctx, ParityShardFilter{MediaID: mediaID})
	if err != nil {
		return nil, err
	}
	for _, shard := range shards {
		if err := checkSeriesPlaceOrder(shard.Place, shard.PayloadBytes, object.GetPlace()); err != nil {
			return nil, err
		}
	}

	// Append it; the member's facts are checked as a whole.
	return l.changeSeriesMember(ctx, mediaID, func(params parity.Params, facts *entity.SeriesMemberProfile) error {
		if facts.WriteState != entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING || facts.Lost {
			return fmt.Errorf("%w, Media %d is sealed or lost and takes no data", ErrInvalidSeries, mediaID)
		}
		if object.GetLengthBytes() > int64(params.K)*params.ShardSize-facts.DataAreaBytes() {
			return fmt.Errorf("%w, a data object of %d bytes exceeds the data area of Media %d", ErrInvalidSeries, object.GetLengthBytes(), mediaID)
		}
		facts.DataObjects = append(facts.DataObjects, proto.Clone(object).(*entity.SeriesDataObject))
		if seal {
			facts.WriteState = entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED
		}
		return nil
	})
}

// SealSeriesMember seals a member with the final valid lengths of its data shards; a sealed member
// stays as it is.
func (l *Library) SealSeriesMember(ctx context.Context, mediaID int64) (*Media, error) {
	return l.changeSeriesMember(ctx, mediaID, func(_ parity.Params, facts *entity.SeriesMemberProfile) error {
		facts.WriteState = entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED
		return nil
	})
}

// changeSeriesMember rewrites one data member's series facts in a transaction, deriving its data
// shards from the data objects that change leaves.
func (l *Library) changeSeriesMember(
	ctx context.Context, mediaID int64, change func(parity.Params, *entity.SeriesMemberProfile) error,
) (*Media, error) {
	var changed *Media
	if err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		// Read the member, which another writer may be changing, with the parameters of its series.
		value := new(Media)
		if err := lockRow(tx).First(value, mediaID).Error; err != nil {
			return fmt.Errorf("get Media series member failed, media_id=%d, %w", mediaID, err)
		}
		if value.SeriesID == nil || value.Profile.GetSeries().GetClosing() {
			return fmt.Errorf("%w, Media %d is not a data member of a series", ErrInvalidSeries, mediaID)
		}
		series := new(MediaSeries)
		if err := tx.First(series, *value.SeriesID).Error; err != nil {
			return fmt.Errorf("get Media series failed, id=%d, %w", *value.SeriesID, err)
		}

		// Record the data shards that hold data; the rest of the data area counts as zeros.
		params, facts := series.Params(), value.Profile.Series
		if err := change(params, facts); err != nil {
			return err
		}
		facts.DataShards = facts.DataShards[:0]
		for index, area := 1, facts.DataAreaBytes(); index <= params.K && params.ShardLength(area, index) > 0; index++ {
			group, _ := params.DataGroup(parity.DataShard{Member: int(*value.SeriesNumber), Index: index})
			facts.DataShards = append(facts.DataShards, &entity.SeriesDataShard{
				Index: uint32(index), Group: int64(group), ValidLengthBytes: params.ShardLength(area, index),
			})
		}
		if err := validateSeriesMember(value); err != nil {
			return err
		}
		if err := tx.Model(&Media{ID: mediaID}).Update("profile", value.Profile).Error; err != nil {
			return fmt.Errorf("update Media series member failed, media_id=%d, %w", mediaID, err)
		}
		changed = value
		return nil
	}); err != nil {
		return nil, err
	}
	return changed, nil
}

// CloseSeries records the closing time once the series' closing Media hold every parity shard that no
// data member carries; a closed series stays as it is.
func (l *Library) CloseSeries(ctx context.Context, id int64) (*MediaSeries, error) {
	var closed *MediaSeries
	if err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		series, members, err := readSeries(tx, id)
		if err != nil {
			return err
		}
		if series.ClosedAtNS != nil {
			closed = series
			return nil
		}

		// Find the last data member and the parity shards that closing Media hold.
		last := LastDataMember(members)
		if last == nil {
			return fmt.Errorf("%w, series %d has no data member to protect", ErrInvalidSeries, id)
		}
		if last.Profile.Series.WriteState != entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED {
			return fmt.Errorf("%w, member %d of series %d is not sealed", ErrInvalidSeries, *last.SeriesNumber, id)
		}
		closing := make(map[int64]struct{})
		for _, member := range members {
			if member.Profile.GetSeries().GetClosing() {
				closing[member.ID] = struct{}{}
			}
		}
		var shards []*ParityShard
		if err := tx.Select("group_number", "shard_index", "media_id").Where("series_id = ?", id).Find(&shards).Error; err != nil {
			return fmt.Errorf("list parity shards failed, series_id=%d, %w", id, err)
		}
		held := make(map[parity.ParityShard]struct{}, len(shards))
		for _, shard := range shards {
			if _, ok := closing[shard.MediaID]; ok {
				held[parity.ParityShard{Group: int(shard.GroupNumber), Index: shard.ShardIndex}] = struct{}{}
			}
		}

		// Every parity shard that would land after the last data member must be among them.
		for _, media := range series.Params().Closing(int(*last.SeriesNumber)) {
			for _, shard := range media {
				if _, ok := held[shard]; !ok {
					return fmt.Errorf("%w, no closing Media of series %d holds parity shard %d of group %d", ErrInvalidSeries, id, shard.Index, shard.Group)
				}
			}
		}
		now := time.Now().UnixNano()
		if err := tx.Model(&MediaSeries{}).Where("id = ?", id).Update("closed_at_ns", now).Error; err != nil {
			return fmt.Errorf("close Media series failed, series_id=%d, %w", id, err)
		}
		series.ClosedAtNS = &now
		closed = series
		return nil
	}); err != nil {
		return nil, err
	}
	return closed, nil
}

// LastDataMember returns the last member with a data area among members in series-number order, nil
// when there is none.
func LastDataMember(members []*Media) *Media {
	for index := len(members) - 1; index >= 0; index-- {
		if !members[index].Profile.GetSeries().GetClosing() {
			return members[index]
		}
	}
	return nil
}

// ListOpenSeries returns the series that have members and are not closed, in ID order.
func (l *Library) ListOpenSeries(ctx context.Context) ([]*MediaSeries, error) {
	var series []*MediaSeries
	if err := l.readDB().WithContext(ctx).
		Where("closed_at_ns IS NULL AND EXISTS (SELECT 1 FROM media WHERE media.series_id = media_series.id)").
		Order("id").Find(&series).Error; err != nil {
		return nil, fmt.Errorf("list open Media series failed, %w", err)
	}
	return series, nil
}

// DefaultSeries returns the series a Job's next Media joins unless the user chooses another, nil for
// none: the series of the previous Media the Job wrote, or, for the Job's first Media
// (previousMediaID 0), the open series written most recently. A closed series and one with a closing Media
// are never the default. The Library does not record that closing has begun without one, so such a series
// can be the default although it refuses the write.
func (l *Library) DefaultSeries(ctx context.Context, previousMediaID int64) (*MediaSeries, error) {
	// Later Media follow the one before them.
	if previousMediaID != 0 {
		media, err := l.MGetMedia(ctx, previousMediaID)
		if err != nil {
			return nil, err
		}
		previous := media[previousMediaID]
		if previous == nil || previous.SeriesID == nil {
			return nil, nil
		}
		series, err := l.GetSeries(ctx, *previous.SeriesID)
		if err != nil || series.ClosedAtNS != nil {
			return nil, err
		}
		if last, err := l.lastOpenMember(ctx, series.ID); err != nil || last == nil {
			return nil, err
		}
		return series, nil
	}

	// Only a series' last data member takes writes, so its registration and its newest copy tell when
	// the series was written last.
	open, err := l.ListOpenSeries(ctx)
	if err != nil {
		return nil, err
	}
	var latest *MediaSeries
	written := int64(math.MinInt64)
	for _, series := range open {
		last, err := l.lastOpenMember(ctx, series.ID)
		if err != nil {
			return nil, err
		}
		if last == nil {
			continue
		}
		var newest int64
		if err := l.readDB().WithContext(ctx).Model(ModelPosition).Where("media_id = ? AND is_dir = ?", last.ID, false).
			Select("COALESCE(MAX(written_at_ns), 0)").Scan(&newest).Error; err != nil {
			return nil, fmt.Errorf("read the newest copy of Media failed, media_id=%d, %w", last.ID, err)
		}
		if at := max(last.CreatedAtNS, newest); at > written {
			latest, written = series, at
		}
	}
	return latest, nil
}

// lastOpenMember returns the last member of a series, nil when that is a closing Media, after which the
// series takes no data member.
func (l *Library) lastOpenMember(ctx context.Context, seriesID int64) (*Media, error) {
	last := new(Media)
	if err := l.readDB().WithContext(ctx).Where("series_id = ?", seriesID).Order("series_number DESC").Limit(1).Find(last).Error; err != nil {
		return nil, fmt.Errorf("read the last Media series member failed, series_id=%d, %w", seriesID, err)
	}
	if last.ID == 0 || last.Profile.GetSeries().GetClosing() {
		return nil, nil
	}
	return last, nil
}

// readSeries reads a series with its members in series-number order inside a transaction.
func readSeries(tx *gorm.DB, id int64) (*MediaSeries, []*Media, error) {
	series := new(MediaSeries)
	if err := tx.First(series, id).Error; err != nil {
		return nil, nil, fmt.Errorf("get Media series failed, id=%d, %w", id, err)
	}
	var members []*Media
	if err := tx.Where("series_id = ?", id).Order("series_number").Find(&members).Error; err != nil {
		return nil, nil, fmt.Errorf("list Media series members failed, series_id=%d, %w", id, err)
	}
	return series, members, nil
}

// checkNextMember checks that a series takes a member with this number now.
func checkNextMember(series *MediaSeries, members []*Media, number int64, closing bool) error {
	if series.ClosedAtNS != nil {
		return usertext.With(fmt.Errorf("%w, series %d is closed", ErrInvalidSeries, series.ID), "This Media series is closed. Select another Media series.")
	}
	next := int64(1)
	for _, member := range members {
		facts := member.Profile.GetSeries()
		if facts.GetWriteState() != entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED {
			return fmt.Errorf("%w, member %d of series %d is not sealed", ErrInvalidSeries, *member.SeriesNumber, series.ID)
		}
		if facts.GetClosing() && !closing {
			return usertext.With(fmt.Errorf("%w, series %d has closing Media and takes no data member", ErrInvalidSeries, series.ID), "This Media series is being closed and accepts no more data. Select another Media series.")
		}
		next = *member.SeriesNumber + 1
	}
	if closing && next == 1 {
		return fmt.Errorf("%w, series %d has no data member to protect", ErrInvalidSeries, series.ID)
	}
	if number != next {
		return fmt.Errorf("%w, series number %d is not free, the next member of series %d is %d", ErrInvalidSeries, number, series.ID, next)
	}
	return nil
}
