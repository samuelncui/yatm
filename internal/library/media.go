package library

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/samuelncui/yatm/entity"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/gorm/clause"
)

var ModelMedia = new(Media)

const maxMediaPageSize = 1000

// Media is the common Library identity for Tape and mounted offline Volumes.
type Media struct {
	ID            int64                `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	Kind          entity.MediaKind     `gorm:"not null;index:idx_media_kind_identity,unique,priority:1" json:"kind,omitempty"`
	Identity      string               `gorm:"type:varchar(128);not null;index:idx_media_kind_identity,unique,priority:2" json:"identity,omitempty"`
	Name          string               `gorm:"type:varchar(256)" json:"name,omitempty"`
	Profile       *entity.MediaProfile `gorm:"type:bytes;not null" json:"profile,omitempty"`
	CreatedAtNS   int64                `json:"created_at_ns,string"`
	CapacityBytes int64                `json:"capacity_bytes,omitempty"`
	WrittenBytes  int64                `json:"written_bytes,omitempty"`
}

type mediaJSON struct {
	ID            int64            `json:"id,omitempty"`
	Kind          entity.MediaKind `json:"kind,omitempty"`
	Identity      string           `json:"identity,omitempty"`
	Name          string           `json:"name,omitempty"`
	Profile       json.RawMessage  `json:"profile"`
	CreatedAtNS   int64            `json:"created_at_ns,string"`
	CapacityBytes int64            `json:"capacity_bytes,omitempty"`
	WrittenBytes  int64            `json:"written_bytes,omitempty"`
}

func (value Media) MarshalJSON() ([]byte, error) {
	// Keep the typed profile encoding while writing exact decimal-string instants.
	profile, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(value.Profile)
	if err != nil {
		return nil, fmt.Errorf("encode Media profile failed, %w", err)
	}
	return json.Marshal(&mediaJSON{
		ID: value.ID, Kind: value.Kind, Identity: value.Identity, Name: value.Name, Profile: profile,
		CreatedAtNS:   value.CreatedAtNS,
		CapacityBytes: value.CapacityBytes, WrittenBytes: value.WrittenBytes,
	})
}

func (value *Media) UnmarshalJSON(data []byte) error {
	// An old timestamp name cannot silently become an unknown current instant.
	decoded := new(mediaJSON)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(decoded); err != nil {
		return err
	}

	// Validate the typed profile before replacing the caller's complete Media value.
	profile := new(entity.MediaProfile)
	if err := protojson.Unmarshal(decoded.Profile, profile); err != nil {
		return fmt.Errorf("decode Media profile failed, %w", err)
	}
	*value = Media{
		ID: decoded.ID, Kind: decoded.Kind, Identity: decoded.Identity, Name: decoded.Name, Profile: profile,
		CreatedAtNS:   decoded.CreatedAtNS,
		CapacityBytes: decoded.CapacityBytes, WrittenBytes: decoded.WrittenBytes,
	}
	return nil
}

func (Media) TableName() string {
	return "media"
}

// MediaFile is one physical file yielded into a Library commit.
type MediaFile struct {
	Expected *entity.ExpectedFile
	Path     string
	Size     int64
	// StoredSize is the bytes a compressed copy, or any tar copy, occupies on Media; nil means the copy
	// occupies its size.
	StoredSize *int64
	Mode       fs.FileMode
	ModTime    time.Time
	WriteTime  time.Time
	Hash       []byte
	// CheckedAtNS is supplied only after actual content verification and successful Media Finalize.
	CheckedAtNS int64
	HealthJobID int64

	StorageMetadata *entity.StorageMetadata
}

// MediaFileSource yields files in strict Media path order.
type MediaFileSource func(context.Context, func(*MediaFile) error) error

// MediaStats contains aggregate information derived from physical positions.
type MediaStats struct {
	FileCount       int64
	LastWrittenAtNS *int64 `json:"last_written_at_ns,omitempty,string"`
}

// GetMedia returns one Media by Library ID.
func (l *Library) GetMedia(ctx context.Context, id int64) (*Media, error) {
	result := new(Media)
	if err := l.readDB().WithContext(ctx).First(result, id).Error; err != nil {
		return nil, fmt.Errorf("get Media failed, id=%d, %w", id, err)
	}
	return result, nil
}

// MGetMedia returns Media rows keyed by ID.
func (l *Library) MGetMedia(ctx context.Context, ids ...int64) (map[int64]*Media, error) {
	result := make(map[int64]*Media, len(ids))
	if len(ids) == 0 {
		return result, nil
	}

	var rows []*Media
	if err := l.readDB().WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("get Media batch failed, %w", err)
	}
	for _, row := range rows {
		result[row.ID] = row
	}
	return result, nil
}

// GetMediaByIdentity returns the active Media for one backend identity.
func (l *Library) GetMediaByIdentity(
	ctx context.Context,
	kind entity.MediaKind,
	identity string,
) (*Media, error) {
	// Use Find so a normal identity miss does not emit GORM's record-not-found error log.
	result := new(Media)
	query := l.readDB().WithContext(ctx).Where(
		"kind = ? AND identity = ?", kind, entity.NormalizeMediaIdentity(kind, identity),
	).Limit(1).Find(result)
	if query.Error != nil {
		return nil, fmt.Errorf("get Media by identity failed, kind=%s identity=%q, %w", kind, identity, query.Error)
	}

	// Preserve the existing nil result contract for an unregistered identity.
	if query.RowsAffected == 0 {
		return nil, nil
	}
	return result, nil
}

// ListMediaPage returns one bounded Media page and whether another row follows it.
func (l *Library) ListMediaPage(ctx context.Context, filter *entity.MediaFilter) ([]*Media, bool, error) {
	// Validate bounds before converting them or choosing one pagination scheme.
	limit := int64(20)
	if filter != nil && filter.Limit != nil {
		limit = *filter.Limit
	}
	if limit <= 0 {
		return nil, false, fmt.Errorf("%w, Media limit=%d", ErrInvalidPage, limit)
	}
	if limit > maxMediaPageSize {
		return nil, false, fmt.Errorf("%w, Media limit is too large, limit=%d", ErrInvalidPage, limit)
	}
	if filter.GetAfterId() < 0 {
		return nil, false, fmt.Errorf("%w, Media after_id must not be negative", ErrInvalidPage)
	}
	if filter != nil && filter.BeforeId != nil && *filter.BeforeId <= 0 {
		return nil, false, fmt.Errorf("%w, Media before_id must be positive", ErrInvalidPage)
	}
	if filter != nil && filter.AfterId != nil && filter.BeforeId != nil {
		return nil, false, fmt.Errorf("%w, Media after_id and before_id are mutually exclusive", ErrInvalidPage)
	}

	// Search durable fields before pagination; LIKE metacharacters are literal input.
	query := l.readDB().WithContext(ctx)
	if filter != nil && len(filter.Kinds) > 0 {
		query = query.Where("kind IN ?", filter.Kinds)
	}
	if !validText(filter.GetQuery()) {
		return nil, false, fmt.Errorf("%w, Media query is not valid UTF-8 text", ErrInvalidPage)
	}
	if text := strings.TrimSpace(filter.GetQuery()); text != "" {
		query = query.Where(clause.Or(containsExpression("name", text), containsExpression("identity", text)))
	}

	// Both orders page by ID, so a page survives rows deleted before it; newest first is the default.
	switch {
	case filter != nil && filter.AfterId != nil:
		query = query.Where("id > ?", *filter.AfterId).Order("id ASC")
	case filter != nil && filter.BeforeId != nil:
		query = query.Where("id < ?", *filter.BeforeId).Order("id DESC")
	default:
		query = query.Order("id DESC")
	}

	// Read one sentinel row so clients can paginate without an additional count query.
	var rows []*Media
	if err := query.Limit(int(limit) + 1).Find(&rows).Error; err != nil {
		return nil, false, fmt.Errorf("list Media failed, %w", err)
	}
	hasMore := int64(len(rows)) > limit
	if hasMore {
		rows = rows[:limit]
	}
	return rows, hasMore, nil
}

// CreateMedia registers a Media without physical positions.
func (l *Library) CreateMedia(ctx context.Context, value *Media) (*Media, error) {
	// Admit the immutable identity before assigning a missing creation time.
	if err := validateMedia(value); err != nil {
		return nil, err
	}

	// Persist new Media with the current ns clock unless a source time is already known.
	if value.CreatedAtNS == 0 {
		value.CreatedAtNS = time.Now().UnixNano()
	}
	if err := l.db.WithContext(ctx).Create(value).Error; err != nil {
		return nil, fmt.Errorf("create Media failed, kind=%s identity=%q, %w", value.Kind, value.Identity, err)
	}
	return value, nil
}

// MediaDeleteResult reports what one Media deletion removes, or would remove under a dry run.
type MediaDeleteResult struct {
	Media     int64
	Positions int64
}

// DeleteMedia removes Library metadata without changing physical Media files. Each Media loses its
// file Positions and then its directory Positions in bounded writes before its own row, so an
// interruption leaves that Media with the rest of its Positions under their directories and deleting
// it again continues. A dry run counts the same rows without deleting them.
func (l *Library) DeleteMedia(ctx context.Context, dryRun bool, ids ...int64) (*MediaDeleteResult, error) {
	result := new(MediaDeleteResult)
	if len(ids) == 0 {
		return result, nil
	}

	// Resolve the retained selection on the reader pool; an absent Media removes nothing.
	read := l.readDB().WithContext(ctx)
	if dryRun {
		if err := read.Model(ModelMedia).Where("id IN ?", ids).Count(&result.Media).Error; err != nil {
			return nil, fmt.Errorf("resolve Media deletion failed, %w", err)
		}
		if result.Media == 0 {
			return result, nil
		}
		found := read.Model(ModelMedia).Select("id").Where("id IN ?", ids)
		if err := read.Model(ModelPosition).Where("media_id IN (?)", found).Count(&result.Positions).Error; err != nil {
			return nil, fmt.Errorf("count Media positions failed, %w", err)
		}
		return result, nil
	}
	var found []int64
	if err := read.Model(ModelMedia).Where("id IN ?", ids).Order("id").Pluck("id", &found).Error; err != nil {
		return nil, fmt.Errorf("resolve Media deletion failed, %w", err)
	}

	// Page each Media's file Positions and then its directories in path order, deleting every page by
	// ID, then the Media row; an interruption never leaves a file without its directories.
	write := l.db.WithContext(ctx)
	for _, mediaID := range found {
		for _, directories := range []bool{false, true} {
			var after string
			for {
				var page []*Position
				if err := read.Select("id", "path").Where("media_id = ? AND is_dir = ? AND path > ?", mediaID, directories, after).
					Order("path").Limit(positionBatchSize).Find(&page).Error; err != nil {
					return nil, fmt.Errorf("list Media positions failed, media_id=%d after=%q, %w", mediaID, after, err)
				}
				if len(page) == 0 {
					break
				}
				positions := make([]int64, 0, len(page))
				for _, position := range page {
					positions = append(positions, position.ID)
				}
				deleted := write.Where("id IN ?", positions).Delete(ModelPosition)
				if deleted.Error != nil {
					return nil, fmt.Errorf("delete Media positions failed, media_id=%d, %w", mediaID, deleted.Error)
				}
				result.Positions += deleted.RowsAffected
				after = page[len(page)-1].Path
			}
		}
		deleted := write.Where("id = ?", mediaID).Delete(ModelMedia)
		if deleted.Error != nil {
			return nil, fmt.Errorf("delete Media failed, media_id=%d, %w", mediaID, deleted.Error)
		}
		result.Media += deleted.RowsAffected
	}
	return result, nil
}

// GetMediaStats returns bounded aggregates for one Media.
func (l *Library) GetMediaStats(ctx context.Context, mediaID int64) (*MediaStats, error) {
	// Zero remains an unknown write time and cannot displace a known pre-epoch instant.
	result := new(MediaStats)
	if err := l.readDB().WithContext(ctx).Model(ModelPosition).Where("media_id = ? AND is_dir = ?", mediaID, false).
		Select("COUNT(*) AS file_count, MAX(NULLIF(written_at_ns, 0)) AS last_written_at_ns").Scan(result).Error; err != nil {
		return nil, fmt.Errorf("read Media stats failed, media_id=%d, %w", mediaID, err)
	}
	return result, nil
}

func validateMedia(value *Media) error {
	// Normalize the backend identity before validating its immutable profile.
	if value == nil {
		return fmt.Errorf("Media is nil")
	}
	value.Identity = entity.NormalizeMediaIdentity(value.Kind, value.Identity)
	if value.Identity == "" {
		return fmt.Errorf("Media identity is empty")
	}
	if value.Profile == nil {
		return fmt.Errorf("Media profile is nil")
	}

	// Each backend owns the identity and profile facts needed by its consumers.
	switch value.Kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		profile := value.Profile.GetTape()
		if profile == nil {
			return fmt.Errorf("Tape Media profile is invalid")
		}
		switch profile.GetFormat().(type) {
		case *entity.TapeProfile_Ltfs:
		case *entity.TapeProfile_Tar:
			if err := entity.ValidateTarProfile(profile.GetTar()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("Tape Media format is unsupported")
		}
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		if value.Profile.GetVolume() == nil {
			return fmt.Errorf("Volume Media profile is invalid")
		}
		if err := entity.ValidateVolumeIdentity(value.Identity); err != nil {
			return fmt.Errorf("Volume Media identity is invalid, %w", err)
		}
	case entity.MediaKind_MEDIA_KIND_DISC:
		profile := value.Profile.GetDisc()
		if profile == nil {
			return fmt.Errorf("Disc Media profile is invalid")
		}
	default:
		return fmt.Errorf("unsupported Media kind, kind=%s", value.Kind)
	}
	return nil
}

// KeepsSignature reports whether an Archive keeps the original's recorded content identity: the copy
// read the same signature, so the version keeps the original's own mode and mtime.
func KeepsSignature(expected *entity.ExpectedFile, signature []byte) bool {
	return len(expected.Signature) != 0 && bytes.Equal(expected.Signature, signature)
}
