package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

var (
	// ErrInvalidSeries marks a Media series, member or parity shard record the Library refuses.
	ErrInvalidSeries = errors.New("invalid Media series")
	// ErrSeriesHasMembers marks a request that needs a Media series without members.
	ErrSeriesHasMembers = errors.New("Media series has members")
)

// MediaSeries is the Library record of a Media series. Its members are the Media rows that name it.
type MediaSeries struct {
	ID   int64  `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	Name string `gorm:"type:varchar(256);not null" json:"name"`
	// StoredParams is the stored form of the coding parameters; Params reads them.
	StoredParams *entity.SeriesParams `gorm:"column:params;type:bytes;not null" json:"params"`
	CreatedAtNS  int64                `json:"created_at_ns,string"`
	// ClosedAtNS is absent while the series is open.
	ClosedAtNS *int64 `json:"closed_at_ns,omitempty,string"`
}

func (MediaSeries) TableName() string { return "media_series" }

// Params returns the coding parameters the series fixes.
func (s *MediaSeries) Params() parity.Params {
	return parity.Params{
		K: int(s.StoredParams.GetK()), M: int(s.StoredParams.GetM()), ShardSize: s.StoredParams.GetShardSizeBytes(),
	}
}

// ToEntity returns the wire form of the series.
func (s *MediaSeries) ToEntity() *entity.MediaSeries {
	return &entity.MediaSeries{
		Id: s.ID, Name: s.Name, K: s.StoredParams.GetK(), M: s.StoredParams.GetM(),
		ShardSizeBytes: s.StoredParams.GetShardSizeBytes(), Code: s.StoredParams.GetCode(),
		CreatedAtNs: s.CreatedAtNS, ClosedAtNs: s.ClosedAtNS,
	}
}

func validateSeries(value *MediaSeries) error {
	value.Name = strings.TrimSpace(value.Name)
	if value.Name == "" || len(value.Name) > 256 || !utf8.ValidString(value.Name) || strings.ContainsRune(value.Name, 0) {
		return usertext.With(fmt.Errorf("%w, name %q must be nonempty valid UTF-8 of at most 256 bytes", ErrInvalidSeries, value.Name), "Give the Media series a name of 1 to 256 bytes.")
	}
	if err := value.Params().Validate(); err != nil {
		return fmt.Errorf("%w, %w", ErrInvalidSeries, err)
	}
	if code := value.StoredParams.GetCode(); code != entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256 {
		return fmt.Errorf("%w, code %s is unsupported", ErrInvalidSeries, code)
	}
	return nil
}

// CreateSeries records a new open Media series.
func (l *Library) CreateSeries(ctx context.Context, value *MediaSeries) (*MediaSeries, error) {
	if err := validateSeries(value); err != nil {
		return nil, err
	}

	// A new series is created now unless the caller knows its creation time.
	if value.CreatedAtNS == 0 {
		value.CreatedAtNS = time.Now().UnixNano()
	}
	if err := l.db.WithContext(ctx).Create(value).Error; err != nil {
		return nil, fmt.Errorf("create Media series failed, name=%q, %w", value.Name, err)
	}
	return value, nil
}

// GetSeries returns one Media series; an absent series is gorm.ErrRecordNotFound.
func (l *Library) GetSeries(ctx context.Context, id int64) (*MediaSeries, error) {
	result := new(MediaSeries)
	if err := l.readDB().WithContext(ctx).First(result, id).Error; err != nil {
		return nil, fmt.Errorf("get Media series failed, id=%d, %w", id, err)
	}
	return result, nil
}

// ListSeriesPage returns one newest-first page of Media series whose name contains query, only open ones
// when openOnly is set, continuing after beforeID when it is set, and whether another page follows.
func (l *Library) ListSeriesPage(ctx context.Context, query string, openOnly bool, limit, beforeID *int64) ([]*MediaSeries, bool, error) {
	// Validate bounds before building the query.
	size := int64(20)
	if limit != nil {
		size = *limit
	}
	if size <= 0 || size > maxMediaPageSize {
		return nil, false, fmt.Errorf("%w, Media series limit=%d must be between 1 and %d", ErrInvalidPage, size, maxMediaPageSize)
	}
	if beforeID != nil && *beforeID <= 0 {
		return nil, false, fmt.Errorf("%w, Media series before_id must be positive", ErrInvalidPage)
	}

	// Search the name before paging by ID, so a page survives series deleted before it.
	request := l.readDB().WithContext(ctx)
	if !validText(query) {
		return nil, false, fmt.Errorf("%w, Media series query is not valid UTF-8 text", ErrInvalidPage)
	}
	if text := strings.TrimSpace(query); text != "" {
		request = request.Where(containsExpression("name", text))
	}
	if openOnly {
		request = request.Where("closed_at_ns IS NULL")
	}
	if beforeID != nil {
		request = request.Where("id < ?", *beforeID)
	}
	var rows []*MediaSeries
	if err := request.Order("id DESC").Limit(int(size) + 1).Find(&rows).Error; err != nil {
		return nil, false, fmt.Errorf("list Media series failed, %w", err)
	}
	hasMore := int64(len(rows)) > size
	if hasMore {
		rows = rows[:size]
	}
	return rows, hasMore, nil
}

// ListSeriesMembers returns the members of a Media series in series-number order.
func (l *Library) ListSeriesMembers(ctx context.Context, seriesID int64) ([]*Media, error) {
	var members []*Media
	if err := l.readDB().WithContext(ctx).Where("series_id = ?", seriesID).Order("series_number").Find(&members).Error; err != nil {
		return nil, fmt.Errorf("list Media series members failed, series_id=%d, %w", seriesID, err)
	}
	return members, nil
}

// DeleteSeries deletes a Media series without members. removeScratch, when set, removes the series'
// scratch files first, so a failed removal leaves the record for a repeated deletion.
func (l *Library) DeleteSeries(ctx context.Context, id int64, removeScratch func(seriesID int64) error) error {
	// Only an existing series without members can go; members keep their series' facts.
	if _, err := l.GetSeries(ctx, id); err != nil {
		return err
	}
	var members int64
	if err := l.readDB().WithContext(ctx).Model(ModelMedia).Where("series_id = ?", id).Count(&members).Error; err != nil {
		return fmt.Errorf("count Media series members failed, series_id=%d, %w", id, err)
	}
	if members > 0 {
		return usertext.With(fmt.Errorf("%w, series_id=%d members=%d", ErrSeriesHasMembers, id, members), "This Media series still has Media. You can delete only a series without Media.")
	}

	// Remove the scratch files before the record that names them.
	if removeScratch != nil {
		if err := removeScratch(id); err != nil {
			return fmt.Errorf("remove Media series scratch failed, series_id=%d, %w", id, err)
		}
	}
	if err := l.db.WithContext(ctx).Delete(&MediaSeries{}, id).Error; err != nil {
		return fmt.Errorf("delete Media series failed, series_id=%d, %w", id, err)
	}
	return nil
}

// MarkMediaLost records that a Media series member is lost; other Media are deleted instead. Its profile
// records the loss first, after which the member takes no data and no copies, and then its copies and the
// parity shards it holds become missing in bounded writes. Marking it again continues an interrupted
// marking.
func (l *Library) MarkMediaLost(ctx context.Context, id int64) error {
	// A write that is still in progress publishes nothing after this, so the listing below misses no copy.
	if err := l.setMediaLost(ctx, id, true); err != nil {
		return err
	}

	// Mark the member's file copies missing in bounded ID pages of one listing.
	read, write := l.readDB().WithContext(ctx), l.db.WithContext(ctx)
	detail := &entity.PositionHealthDetail{CheckedAtNs: time.Now().UnixNano()}
	missing := map[string]any{"health_status": entity.PositionHealth_POSITION_HEALTH_MISSING, "health_detail": detail}
	var positionIDs []int64
	if err := read.Model(ModelPosition).Where("media_id = ? AND is_dir = ?", id, false).Pluck("id", &positionIDs).Error; err != nil {
		return fmt.Errorf("list lost Media positions failed, media_id=%d, %w", id, err)
	}
	for page := range slices.Chunk(positionIDs, positionBatchSize) {
		if err := write.Model(&Position{}).Where("id IN ?", page).Updates(missing).Error; err != nil {
			return fmt.Errorf("mark lost Media positions missing failed, media_id=%d, %w", id, err)
		}
	}

	// A member holds at most k + m − 1 parity shards, so one write marks them all.
	if err := write.Model(&ParityShard{}).Where("media_id = ?", id).Updates(missing).Error; err != nil {
		return fmt.Errorf("mark lost Media parity shards missing failed, media_id=%d, %w", id, err)
	}
	return nil
}

// KeepMediaLost makes a loss that was marked while a Job read the member outlast what the Job then recorded
// of it: its copies and parity shards become missing again. read is the Media's record when the read began. A
// member that was lost already, or is not lost now, stays as the Job left it.
func (l *Library) KeepMediaLost(ctx context.Context, read *Media) error {
	if series := read.Profile.GetSeries(); series == nil || series.Lost {
		return nil
	}
	current, err := l.GetMedia(ctx, read.ID)
	if err != nil || !current.Profile.GetSeries().GetLost() {
		return err
	}
	return l.MarkMediaLost(ctx, read.ID)
}

// MarkMediaFound records that a lost Media series member is there again. Its copies and parity shards keep
// the health their own checks record.
func (l *Library) MarkMediaFound(ctx context.Context, id int64) error {
	return l.setMediaLost(ctx, id, false)
}

// setMediaLost records in a Media series member's facts whether it is lost and leaves its other facts as a
// Job that writes the member left them.
func (l *Library) setMediaLost(ctx context.Context, id int64, lost bool) error {
	return resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		// Read the current facts; only a series member has them.
		current := new(Media)
		if err := lockRow(tx).Select("id", "profile").First(current, id).Error; err != nil {
			return fmt.Errorf("read Media series member failed, media_id=%d, %w", id, err)
		}
		if current.Profile.GetSeries() == nil {
			return fmt.Errorf("%w, Media %d is not a Media series member", ErrInvalidSeries, id)
		}

		// Change only the mark.
		current.Profile.Series.Lost = lost
		if err := tx.Model(&Media{ID: id}).Update("profile", current.Profile).Error; err != nil {
			return fmt.Errorf("record whether Media is lost failed, media_id=%d, lost=%t, %w", id, lost, err)
		}
		return nil
	})
}

// validateSeriesMember requires a Media's series, series number and series facts together.
func validateSeriesMember(value *Media) error {
	series := value.Profile.GetSeries()
	if value.SeriesID == nil && value.SeriesNumber == nil && series == nil {
		return nil
	}
	if value.SeriesID == nil || *value.SeriesID <= 0 || value.SeriesNumber == nil || *value.SeriesNumber < 1 || series == nil {
		return fmt.Errorf("%w, a member needs its series, a series number from 1 and its series facts", ErrInvalidSeries)
	}

	// The facts describe a writing or sealed member; a closing Media has no data area.
	switch series.WriteState {
	case entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED:
	default:
		return fmt.Errorf("%w, member write state %s is invalid", ErrInvalidSeries, series.WriteState)
	}
	if series.Closing && (len(series.DataObjects) > 0 || len(series.DataShards) > 0) {
		return fmt.Errorf("%w, a closing Media holds only parity shards", ErrInvalidSeries)
	}

	// Each data object has its own place on this kind of Media, on a Tape behind the one before, and a
	// length.
	paths := make(map[string]struct{}, len(series.DataObjects))
	for index, object := range series.DataObjects {
		if err := validateSeriesPlace(value.Profile, object.GetPlace(), "data"); err != nil {
			return err
		}
		if object.LengthBytes < 0 {
			return fmt.Errorf("%w, data object length %d is negative", ErrInvalidSeries, object.LengthBytes)
		}
		if path := object.Place.GetPath(); path != "" {
			if _, found := paths[path]; found {
				return fmt.Errorf("%w, data object %q is recorded twice", ErrInvalidSeries, path)
			}
			paths[path] = struct{}{}
		}
		if index > 0 {
			previous := series.DataObjects[index-1]
			if err := checkSeriesPlaceOrder(previous.Place, previous.LengthBytes, object.Place); err != nil {
				return err
			}
		}
	}

	// Each data shard appears once with its parity group and valid length.
	indexes := make(map[uint32]struct{}, len(series.DataShards))
	for _, shard := range series.DataShards {
		if shard.Index < 1 || shard.Group < 1 || shard.ValidLengthBytes < 0 {
			return fmt.Errorf("%w, data shard %d of group %d is invalid", ErrInvalidSeries, shard.Index, shard.Group)
		}
		if _, found := indexes[shard.Index]; found {
			return fmt.Errorf("%w, data shard %d is recorded twice", ErrInvalidSeries, shard.Index)
		}
		indexes[shard.Index] = struct{}{}
	}
	return nil
}

// validateSeriesPlace checks that place names an object under .yatm/<directory>/: a Tape file on a tar
// Tape, a path on other Media. A nil profile checks only the place itself.
func validateSeriesPlace(profile *entity.MediaProfile, place *entity.SeriesPlace, directory string) error {
	tar := profile.GetTape().GetTar() != nil
	switch value := place.GetPlace().(type) {
	case *entity.SeriesPlace_TapeFile:
		if profile != nil && !tar {
			return fmt.Errorf("%w, a Tape file places objects only on a tar Tape", ErrInvalidSeries)
		}
	case *entity.SeriesPlace_Path:
		if tar {
			return fmt.Errorf("%w, a tar Tape places objects by Tape file", ErrInvalidSeries)
		}
		if place.OffsetBytes != 0 {
			return fmt.Errorf("%w, object path %q has a Tape offset", ErrInvalidSeries, value.Path)
		}
		prefix := ".yatm/" + directory + "/"
		if !strings.HasPrefix(value.Path, prefix) || len(value.Path) == len(prefix) {
			return fmt.Errorf("%w, object path %q is not under %s", ErrInvalidSeries, value.Path, prefix)
		}
		if err := entity.ValidateRelativePath(value.Path); err != nil {
			return fmt.Errorf("%w, %w", ErrInvalidSeries, err)
		}
	default:
		return fmt.Errorf("%w, object place is missing", ErrInvalidSeries)
	}
	return nil
}

// checkSeriesPlaceOrder checks that an object on a Tape lies behind the previous one of its member, of
// which at least length bytes are on the Tape. Paths have no order.
func checkSeriesPlaceOrder(previous *entity.SeriesPlace, length int64, place *entity.SeriesPlace) error {
	if _, ok := place.GetPlace().(*entity.SeriesPlace_TapeFile); !ok {
		return nil
	}
	if place.GetTapeFile() <= previous.GetTapeFile() || place.OffsetBytes < previous.GetOffsetBytes()+uint64(length) {
		return fmt.Errorf("%w, Tape file %d at offset %d does not follow Tape file %d at offset %d with %d bytes", ErrInvalidSeries,
			place.GetTapeFile(), place.OffsetBytes, previous.GetTapeFile(), previous.GetOffsetBytes(), length)
	}
	return nil
}
