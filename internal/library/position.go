package library

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ModelPosition = new(Position)
)

type Position struct {
	ID          int64  `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	MediaID     int64  `gorm:"index:idx_positions_media_parent,priority:1;index:idx_positions_media_files,priority:1;index:idx_positions_media_path,unique,priority:1" json:"media_id,omitempty"`
	Path        string `gorm:"type:varchar(4096);index:idx_positions_media_parent,priority:3;index:idx_positions_media_path,unique,priority:2" json:"path,omitempty"`
	IsDir       bool   `gorm:"not null;default:false;index:idx_positions_media_files,priority:2" json:"is_dir,omitempty"`
	WrittenAtNS int64  `gorm:"index:idx_positions_media_files,priority:3" json:"written_at_ns,string"`

	// ParentPath is derived from Path on save for the directory index; it is not exported.
	ParentPath string `gorm:"type:varchar(4096);index:idx_positions_media_parent,priority:2" json:"-"`

	// Content: the signature identifies it, and Size is the content size SQL sums.
	Signature []byte `gorm:"type:varbinary(256);index:idx_positions_signature" json:"signature,omitempty"`
	Size      int64  `json:"size,omitempty"`
	// StoredSize is the bytes a copy YATM compressed, or any tar copy, occupies on Media; nil means the
	// copy occupies its size.
	StoredSize *int64 `json:"stored_size,omitempty"`

	// FileDetail holds the file attributes of the copy on its Media.
	FileDetail *entity.PositionFile `gorm:"type:bytes" json:"file_detail,omitempty"`
	// StorageMetadata holds where and how the copy sits on its Media; the read order derives from it.
	StorageMetadata *entity.StorageMetadata `gorm:"type:bytes" json:"storage_metadata,omitempty"`

	// Health is the latest read of the copy's content; only its status is filtered by SQL.
	HealthStatus entity.PositionHealth        `gorm:"not null;default:1;index:idx_positions_health" json:"health_status,omitempty"`
	HealthDetail *entity.PositionHealthDetail `gorm:"type:bytes" json:"health_detail,omitempty"`
}

func (position *Position) BeforeSave(*gorm.DB) error {
	// A copy just written or first found has nothing to compare with and is healthy.
	if position.HealthStatus == entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
		position.HealthStatus = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	}
	position.ParentPath = positionParentPath(position.Path)
	position.Signature = nullableSignature(position.Signature)
	return nil
}

// positionParentPath derives the directory index key of a Position: the parent directory's path with
// its trailing slash, or empty for a top-level entry. Directory Paths end with a slash.
func positionParentPath(value string) string {
	value = strings.TrimSuffix(value, "/")
	if index := strings.LastIndexByte(value, '/'); index >= 0 {
		return value[:index+1]
	}
	return ""
}

// StorageOrder derives the key that orders the read of this copy on its Media.
func (position *Position) StorageOrder() []byte { return entity.StorageOrder(position.StorageMetadata) }

// PositionSource yields physical file positions in path order.
type PositionSource func(context.Context, func(*Position) error) error

// ListPositionsPage returns immediate children using a stable path cursor.
func (l *Library) ListPositionsPage(
	ctx context.Context,
	mediaID int64,
	parentPath string,
	after string,
	limit int,
) ([]*Position, bool, error) {
	if limit <= 0 {
		return nil, false, fmt.Errorf("list Media positions failed, limit=%d", limit)
	}

	// Read one sentinel row from the composite parent-and-path index.
	positions := make([]*Position, 0, limit+1)
	if err := l.readDB().WithContext(ctx).
		Where("media_id = ? AND parent_path = ? AND path > ?", mediaID, parentPath, after).
		Order("path ASC").Limit(limit + 1).Find(&positions).Error; err != nil {
		return nil, false, fmt.Errorf(
			"list Media positions failed, media_id=%d parent=%q after=%q, %w",
			mediaID, parentPath, after, err,
		)
	}
	hasMore := len(positions) > limit
	if hasMore {
		positions = positions[:limit]
	}
	return positions, hasMore, nil
}

// ListMediaFilePositions returns one physical Position page in path order.
func (l *Library) ListMediaFilePositions(
	ctx context.Context,
	mediaID int64,
	after string,
	limit int,
) ([]*Position, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list Media file positions failed, limit=%d", limit)
	}
	positions := make([]*Position, 0, limit)
	if err := l.readDB().WithContext(ctx).
		Where("media_id = ? AND is_dir = ? AND path > ?", mediaID, false, after).
		Order("path").Limit(limit).Find(&positions).Error; err != nil {
		return nil, fmt.Errorf(
			"list Media file positions failed, media_id=%d after=%q, %w", mediaID, after, err,
		)
	}
	return positions, nil
}

// ListMediaPositionsByHealth returns one page of the Media's file copies whose health is one of
// health, in path order after a path cursor.
func (l *Library) ListMediaPositionsByHealth(
	ctx context.Context,
	mediaID int64,
	health []entity.PositionHealth,
	after string,
	limit int,
) ([]*Position, bool, error) {
	if limit <= 0 {
		return nil, false, fmt.Errorf("list Media positions by health failed, limit=%d", limit)
	}

	// Read one sentinel row to report whether another page follows.
	positions := make([]*Position, 0, limit+1)
	if err := l.readDB().WithContext(ctx).
		Where("media_id = ? AND is_dir = ? AND health_status IN ? AND path > ?", mediaID, false, health, after).
		Order("path").Limit(limit + 1).Find(&positions).Error; err != nil {
		return nil, false, fmt.Errorf(
			"list Media positions by health failed, media_id=%d after=%q, %w", mediaID, after, err,
		)
	}
	hasMore := len(positions) > limit
	if hasMore {
		positions = positions[:limit]
	}
	return positions, hasMore, nil
}

// BuildPositionTree adds directly queryable parent paths and derived directory rows to a sorted manifest.
func BuildPositionTree(ctx context.Context, source PositionSource, yield func(*Position) error) error {
	if source == nil {
		return fmt.Errorf("build Position tree failed, source is nil")
	}
	if yield == nil {
		return fmt.Errorf("build Position tree failed, yield is nil")
	}

	// Close completed directories deepest-first and propagate their aggregate to their parent.
	stack := make([]*Position, 0, 8)
	closeDirectories := func(keep int) error {
		for len(stack) > keep {
			directory := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) > 0 {
				addPositionSummary(stack[len(stack)-1], directory)
			}
			if err := yield(directory); err != nil {
				return err
			}
		}
		return nil
	}

	// Stream files while retaining only the currently open directory chain.
	if err := source(ctx, func(position *Position) error {
		if position == nil {
			return fmt.Errorf("build Position tree failed, position is nil")
		}
		if err := entity.ValidateRelativePath(position.Path); err != nil {
			return fmt.Errorf("build Position tree failed, %w", err)
		}

		directoryPaths := make([]string, 0, 8)
		if directory := path.Dir(position.Path); directory != "." {
			var current string
			for _, name := range strings.Split(directory, "/") {
				current += name + "/"
				directoryPaths = append(directoryPaths, current)
			}
		}

		common := 0
		for common < len(stack) && common < len(directoryPaths) && stack[common].Path == directoryPaths[common] {
			common++
		}
		if err := closeDirectories(common); err != nil {
			return err
		}
		for index := common; index < len(directoryPaths); index++ {
			parentPath := ""
			if index > 0 {
				parentPath = directoryPaths[index-1]
			}
			stack = append(stack, &Position{
				MediaID: position.MediaID, Path: directoryPaths[index], ParentPath: parentPath,
				IsDir: true, FileDetail: &entity.PositionFile{Mode: uint32(fs.ModeDir | fs.ModePerm)},
			})
		}

		position.IsDir = false
		if len(stack) == 0 {
			position.ParentPath = ""
		} else {
			position.ParentPath = stack[len(stack)-1].Path
			addPositionSummary(stack[len(stack)-1], position)
		}
		return yield(position)
	}); err != nil {
		return err
	}
	return closeDirectories(0)
}

func addPositionSummary(target, child *Position) {
	// Unknown zero values must not hide known pre-epoch child times.
	target.Size += child.Size
	if mtime := child.FileDetail.GetMtimeNs(); mtime != 0 && (target.FileDetail.GetMtimeNs() == 0 || target.FileDetail.GetMtimeNs() < mtime) {
		target.FileDetail.MtimeNs = mtime
	}
	if child.WrittenAtNS != 0 && (target.WrittenAtNS == 0 || target.WrittenAtNS < child.WrittenAtNS) {
		target.WrittenAtNS = child.WrittenAtNS
	}
}

// rebuildPositionIndex rebuilds every Media's derived directories inside the caller's import
// transaction, which publishes the rebuilt trees together with the imported Positions.
func rebuildPositionIndex(ctx context.Context, tx *gorm.DB) error {
	// Rebuild one Media at a time, each from its own physical Positions.
	tx = tx.WithContext(ctx)
	var mediaIDs []int64
	if err := tx.Model(&Position{}).Distinct("media_id").Order("media_id").Pluck("media_id", &mediaIDs).Error; err != nil {
		return fmt.Errorf("list Position Media failed, %w", err)
	}
	for _, mediaID := range mediaIDs {
		if err := rebuildMediaPositionIndex(ctx, tx, mediaID); err != nil {
			return err
		}
	}
	return nil
}

// mergeMediaDirectories adds summaries derived from newly appended files to the Media's directory index.
// The appended paths are new, so combining each partial summary with the stored one equals a full rebuild.
func mergeMediaDirectories(tx *gorm.DB, mediaID int64, directories []*Position) error {
	paths := make([]string, 0, len(directories))
	for _, directory := range directories {
		paths = append(paths, directory.Path)
	}
	var stored []*Position
	if err := tx.Where("media_id = ? AND is_dir = ? AND path IN ?", mediaID, true, paths).Find(&stored).Error; err != nil {
		return fmt.Errorf("read Position directories failed, media_id=%d, %w", mediaID, err)
	}
	byPath := make(map[string]*Position, len(stored))
	for _, directory := range stored {
		byPath[directory.Path] = directory
	}

	// Update existing summaries in place and insert directories first reached by this append.
	created := make([]*Position, 0, len(directories))
	for _, directory := range directories {
		existing, ok := byPath[directory.Path]
		if !ok {
			created = append(created, directory)
			continue
		}
		addPositionSummary(existing, directory)
	}
	if len(stored) > 0 {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "id"}}, UpdateAll: true,
		}).CreateInBatches(stored, batchSize).Error; err != nil {
			return fmt.Errorf("update Position directories failed, media_id=%d, %w", mediaID, err)
		}
	}
	if len(created) > 0 {
		if err := tx.CreateInBatches(created, batchSize).Error; err != nil {
			return fmt.Errorf("create Position directories failed, media_id=%d, %w", mediaID, err)
		}
	}
	return nil
}

func rebuildMediaPositionIndex(ctx context.Context, tx *gorm.DB, mediaID int64) error {
	if err := tx.Where("media_id = ? AND is_dir = ?", mediaID, true).Delete(&Position{}).Error; err != nil {
		return fmt.Errorf("clear derived Position directories failed, media_id=%d, %w", mediaID, err)
	}

	positions := make([]*Position, 0, batchSize)
	flush := func() error {
		if len(positions) == 0 {
			return nil
		}
		result := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "id"}}, UpdateAll: true,
		}).CreateInBatches(positions, batchSize)
		if result.Error != nil {
			return fmt.Errorf("write Position index failed, media_id=%d, %w", mediaID, result.Error)
		}
		positions = positions[:0]
		return nil
	}
	yield := func(position *Position) error {
		positions = append(positions, position)
		if len(positions) == batchSize {
			return flush()
		}
		return nil
	}

	var cursorPath string
	var cursorID int64
	source := func(_ context.Context, emit func(*Position) error) error {
		for {
			var files []*Position
			result := tx.Where(
				"media_id = ? AND is_dir = ? AND (path > ? OR (path = ? AND id > ?))",
				mediaID, false, cursorPath, cursorPath, cursorID,
			).Order("path ASC, id ASC").Limit(batchSize).Find(&files)
			if result.Error != nil {
				return fmt.Errorf("read physical Positions failed, media_id=%d, %w", mediaID, result.Error)
			}
			if len(files) == 0 {
				return nil
			}
			for _, file := range files {
				if err := emit(file); err != nil {
					return err
				}
				cursorPath = file.Path
				cursorID = file.ID
			}
		}
	}
	if err := BuildPositionTree(ctx, source, yield); err != nil {
		return err
	}
	return flush()
}

// MediaPathEntry reports whether a Position, a derived directory included, holds path on the Media.
func (l *Library) MediaPathEntry(ctx context.Context, mediaID int64, path string) (exists, directory bool, err error) {
	var position Position
	result := l.readDB().WithContext(ctx).Select("id", "is_dir").Where("media_id = ? AND path = ?", mediaID, path).Limit(1).Find(&position)
	return result.RowsAffected > 0, position.IsDir, result.Error
}
