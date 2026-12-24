package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"time"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// ParityShard is one parity shard written to Media. It is no File's copy, so it is not a Position, and
// Media Scan records its health separately from Position health.
type ParityShard struct {
	ID          int64 `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	SeriesID    int64 `gorm:"not null;index:idx_parity_shards_group,unique,priority:1" json:"series_id"`
	GroupNumber int64 `gorm:"not null;index:idx_parity_shards_group,unique,priority:2" json:"group_number"`
	// ShardIndex is the parity shard's index within its parity group, from 1 to m.
	ShardIndex int `gorm:"not null;index:idx_parity_shards_group,unique,priority:3" json:"shard_index"`
	// MediaID is the member holding the shard, and Place where the shard sits on it.
	MediaID int64               `gorm:"not null;index:idx_parity_shards_media" json:"media_id"`
	Place   *entity.SeriesPlace `gorm:"type:bytes;not null" json:"place"`
	// PayloadBytes and SHA256 describe the payload as written, up to the longest data shard's valid length.
	PayloadBytes int64  `gorm:"not null" json:"payload_bytes"`
	SHA256       []byte `gorm:"type:varbinary(32);not null" json:"sha256"`
	// Health is the latest check of the shard; only its status is filtered by SQL.
	HealthStatus entity.PositionHealth        `gorm:"not null;default:1" json:"health_status,omitempty"`
	HealthDetail *entity.PositionHealthDetail `gorm:"type:bytes" json:"health_detail,omitempty"`
	// DataShards are the parity group's data shards as they were when the shard was computed.
	DataShards *entity.ParityGroupData `gorm:"type:bytes" json:"data_shards,omitempty"`
}

func (ParityShard) TableName() string { return "parity_shards" }

func (shard *ParityShard) BeforeSave(*gorm.DB) error {
	// A shard just written has nothing to compare with and is healthy.
	if shard.HealthStatus == entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
		shard.HealthStatus = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	}
	return nil
}

// ParityShardFilter selects parity shards of one series or held by one Media; Group narrows a series to
// one parity group.
type ParityShardFilter struct {
	SeriesID int64
	Group    *int64
	MediaID  int64
}

// validateParityShard checks a parity shard's own facts; checkParityShard also checks them against its
// series and holding member.
func validateParityShard(value *ParityShard) error {
	if value == nil || value.SeriesID <= 0 || value.MediaID <= 0 || value.GroupNumber < 1 || value.ShardIndex < 1 {
		return fmt.Errorf("%w, a parity shard needs its series, Media, a group and an index from 1", ErrInvalidSeries)
	}
	if err := validateSeriesPlace(nil, value.Place, "parity"); err != nil {
		return err
	}
	if value.PayloadBytes < 0 || len(value.SHA256) != sha256.Size {
		return fmt.Errorf("%w, a parity shard needs a payload length and its SHA-256", ErrInvalidSeries)
	}
	if !parityShardHealth(value.HealthStatus) && value.HealthStatus != entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
		return fmt.Errorf("%w, parity shard health %s is unsupported", ErrInvalidSeries, value.HealthStatus)
	}
	for _, shard := range value.DataShards.GetDataShards() {
		if shard.MediaId <= 0 || shard.SeriesNumber < 1 || shard.Index < 1 || shard.ValidLengthBytes < 0 {
			return fmt.Errorf("%w, data shard %d of member %d is invalid", ErrInvalidSeries, shard.Index, shard.SeriesNumber)
		}
		if shard.Coefficient < 1 || shard.Coefficient > math.MaxUint8 {
			return fmt.Errorf("%w, data shard %d of member %d has coefficient %d, not 1 to 255",
				ErrInvalidSeries, shard.Index, shard.SeriesNumber, shard.Coefficient)
		}
	}
	return nil
}

// checkParityShard checks a parity shard against its series and the member holding it, and completes a
// shard without a check with its record time.
func checkParityShard(series *MediaSeries, holder *Media, value *ParityShard) error {
	// Check the shard's own facts and its place on this member of its series.
	if err := validateParityShard(value); err != nil {
		return err
	}
	if holder.SeriesID == nil || *holder.SeriesID != series.ID {
		return fmt.Errorf("%w, Media %d is not a member of series %d", ErrInvalidSeries, holder.ID, series.ID)
	}
	if err := validateSeriesPlace(holder.Profile, value.Place, "parity"); err != nil {
		return err
	}

	// Indexes and lengths stay within the series' fixed parameters.
	params := series.Params()
	if value.ShardIndex > params.M || value.PayloadBytes > params.ShardSize || len(value.DataShards.GetDataShards()) > params.K {
		return fmt.Errorf("%w, parity shard %d of group %d exceeds the series parameters", ErrInvalidSeries, value.ShardIndex, value.GroupNumber)
	}
	for _, shard := range value.DataShards.GetDataShards() {
		if int(shard.Index) > params.K || shard.ValidLengthBytes > params.ShardSize {
			return fmt.Errorf("%w, data shard %d of member %d exceeds the series parameters", ErrInvalidSeries, shard.Index, shard.SeriesNumber)
		}
	}
	if value.HealthDetail == nil {
		value.HealthDetail = &entity.PositionHealthDetail{CheckedAtNs: time.Now().UnixNano()}
	}
	return nil
}

// parityShardHealth reports whether a check can record this health on a parity shard; pending
// differences belong to Volume copies only.
func parityShardHealth(health entity.PositionHealth) bool {
	switch health {
	case entity.PositionHealth_POSITION_HEALTH_HEALTHY, entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		entity.PositionHealth_POSITION_HEALTH_MISSING, entity.PositionHealth_POSITION_HEALTH_UNREADABLE:
		return true
	default:
		return false
	}
}

// ListParityShards returns the parity shards the filter selects, ordered by series, group and index.
// A series holds at most m shards per parity group, so the result stays bounded by its members.
func (l *Library) ListParityShards(ctx context.Context, filter ParityShardFilter) ([]*ParityShard, error) {
	if filter.SeriesID <= 0 && filter.MediaID <= 0 {
		return nil, fmt.Errorf("%w, list parity shards of a series or a Media", ErrInvalidSeries)
	}

	// Combine the selected conditions on the series group and Media indexes.
	query := l.readDB().WithContext(ctx)
	if filter.SeriesID > 0 {
		query = query.Where("series_id = ?", filter.SeriesID)
	}
	if filter.Group != nil {
		query = query.Where("group_number = ?", *filter.Group)
	}
	if filter.MediaID > 0 {
		query = query.Where("media_id = ?", filter.MediaID)
	}
	var shards []*ParityShard
	if err := query.Order("series_id, group_number, shard_index").Find(&shards).Error; err != nil {
		return nil, fmt.Errorf("list parity shards failed, %w", err)
	}
	return shards, nil
}

// SetParityShardHealth records one completed check of a parity shard.
func (l *Library) SetParityShardHealth(ctx context.Context, id int64, health entity.PositionHealth, checkedAtNS, jobID int64) error {
	if id <= 0 || checkedAtNS == 0 || !parityShardHealth(health) {
		return fmt.Errorf("%w, parity shard check id=%d health=%s checked_at_ns=%d", ErrInvalidSeries, id, health, checkedAtNS)
	}

	// Update only the check; what was written stays as recorded.
	result := l.db.WithContext(ctx).Model(&ParityShard{}).Where("id = ?", id).Updates(map[string]any{
		"health_status": health,
		"health_detail": &entity.PositionHealthDetail{CheckedAtNs: checkedAtNS, JobId: jobID},
	})
	if result.Error != nil {
		return fmt.Errorf("set parity shard health failed, id=%d, %w", id, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("set parity shard health failed, parity shard %d is missing, %w", id, gorm.ErrRecordNotFound)
	}
	return nil
}
