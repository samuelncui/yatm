package library

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

var (
	ModelPosition = new(Position)
)

// Position is a file copy on a Media, or a directory above one (treeTable).
type Position struct {
	ID      int64 `gorm:"primaryKey;autoIncrement" json:"id,omitempty"`
	MediaID int64 `gorm:"not null;index:idx_positions_parent_name,unique,priority:1;index:idx_positions_media_state,priority:1" json:"media_id,omitempty"`

	// ParentID, Name and Path place the row, and change only together. A backup holds the path alone, from
	// which an import derives the rest with the directories.
	ParentID int64  `gorm:"not null;default:0;index:idx_positions_parent_name,unique,priority:2" json:"-"`
	Name     string `gorm:"type:varchar(255);not null;index:idx_positions_parent_name,unique,priority:3" json:"-"`
	Path     string `gorm:"type:varchar(4096);not null" json:"path,omitempty"`
	IsDir    bool   `gorm:"not null;default:false;index:idx_positions_parent_name,unique,priority:4;index:idx_positions_media_state,priority:2" json:"-"`

	// The content and file attributes of the copy, in the same columns as an original's and a version's: the
	// signature identifies the content, and SQL sums Size.
	Signature []byte `gorm:"type:varbinary(256);index:idx_positions_signature" json:"signature,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Mode      uint32 `json:"mode,omitempty"`
	MtimeNS   int64  `json:"mtime_ns,string"`
	// StoredSize is the bytes a copy YATM compressed, or any tar copy, occupies on Media; nil means the
	// copy occupies its size.
	StoredSize  *int64 `json:"stored_size,omitempty"`
	WrittenAtNS int64  `gorm:"index:idx_positions_media_state,priority:4" json:"written_at_ns,string"`

	// StorageMetadata holds where and how the copy sits on its Media; the read order derives from it.
	StorageMetadata *entity.StorageMetadata `gorm:"type:bytes" json:"storage_metadata,omitempty"`

	// Health is the latest read of the copy's content; only its status is filtered by SQL.
	HealthStatus entity.PositionHealth        `gorm:"not null;default:1;index:idx_positions_media_state,priority:3" json:"health_status,omitempty"`
	HealthDetail *entity.PositionHealthDetail `gorm:"type:bytes" json:"health_detail,omitempty"`
}

// positionTable places the Positions of a Media.
var positionTable = &treeTable{name: "positions", owner: "media_id", create: createPositionDirectories}

func createPositionDirectories(tx *gorm.DB, mediaID int64, directories []*treeRow) error {
	positions := make([]*Position, 0, len(directories))
	for _, directory := range directories {
		positions = append(positions, &Position{MediaID: mediaID, ParentID: directory.ParentID, Name: directory.Name,
			Path: directory.Path, IsDir: true, Mode: directoryMode})
	}
	if err := tx.CreateInBatches(positions, positionBatchSize).Error; err != nil {
		return err
	}
	for index, position := range positions {
		directories[index].ID = position.ID
	}
	return nil
}

func (position *Position) treeRow() treeRow {
	return treeRow{ID: position.ID, ParentID: position.ParentID, Name: position.Name, Path: position.Path, IsDir: position.IsDir}
}

func (position *Position) BeforeSave(*gorm.DB) error {
	// A copy just written or first found has nothing to compare with and is healthy.
	if position.HealthStatus == entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
		position.HealthStatus = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	}
	position.Signature = nullableSignature(position.Signature)
	return nil
}

// BeforeCreate places a copy that is created by its path alone, with the directories above it. Work on many
// copies places them together before it creates them.
func (position *Position) BeforeCreate(tx *gorm.DB) error {
	if position.Name != "" {
		return nil
	}
	tree := newPathTree(tx.Session(&gorm.Session{NewDB: true}), positionTable, position.MediaID)
	if err := tree.ensure([]string{position.Path}); err != nil {
		return err
	}
	position.ParentID, position.Name = tree.place(position.Path)
	return nil
}

// AwaitPlace marks a copy that is written with its own ID before the directories above it, which
// PlacePositions then makes.
func (position *Position) AwaitPlace() {
	position.ParentID, position.Name = awaitPlace(position.ID, position.Path)
}

// PlacePositions creates the directories above the copies of table that await their place and puts the copies
// below them.
func PlacePositions(tx *gorm.DB, table string) error {
	return (&treeTable{name: table, owner: positionTable.owner, create: positionTable.create}).placeFiles(tx)
}

// StorageOrder derives the key that orders the read of this copy on its Media.
func (position *Position) StorageOrder() []byte { return entity.StorageOrder(position.StorageMetadata) }

// ListPositionsPage returns the children of a directory by name, after the path of one of them. A directory
// stands behind a file of its name.
func (l *Library) ListPositionsPage(
	ctx context.Context,
	mediaID int64,
	directory string,
	after string,
	limit int,
) ([]*Position, bool, error) {
	if limit <= 0 {
		return nil, false, fmt.Errorf("list Media positions failed, limit=%d", limit)
	}

	// A path without a row has no children.
	db := l.readDB().WithContext(ctx)
	parentID, found, err := newPathTree(db, positionTable, mediaID).directoryAt(directory)
	if err != nil || !found {
		return nil, false, err
	}

	// Read one sentinel row in the order of the unique index.
	query := db.Where("media_id = ? AND parent_id = ?", mediaID, parentID)
	if after != "" {
		_, name := splitPlace(after)
		query = query.Where("(name, is_dir) > (?, ?)", name, isDirectoryPath(after))
	}
	positions := make([]*Position, 0, limit+1)
	if err := query.Order("name, is_dir").Limit(limit + 1).Find(&positions).Error; err != nil {
		return nil, false, fmt.Errorf(
			"list Media positions failed, media_id=%d parent=%q after=%q, %w",
			mediaID, directory, after, err,
		)
	}
	hasMore := len(positions) > limit
	if hasMore {
		positions = positions[:limit]
	}
	return positions, hasMore, nil
}

// ListMediaFilePositions returns one page of the file copies of a Media after the path of one of them. Copies
// of one directory stand together, by name.
func (l *Library) ListMediaFilePositions(
	ctx context.Context,
	mediaID int64,
	after string,
	limit int,
) ([]*Position, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("list Media file positions failed, limit=%d", limit)
	}
	tree := newPathTree(l.readDB().WithContext(ctx), positionTable, mediaID)
	cursor, err := tree.cursor(after)
	if err != nil {
		return nil, err
	}
	return filesAfter[Position](tree, cursor, limit)
}

// ListMediaPositionsByHealth returns one page of the Media's file copies whose health is one of health,
// ordered and continued like ListMediaFilePositions.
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
	tree := newPathTree(l.readDB().WithContext(ctx), positionTable, mediaID)
	cursor, err := tree.cursor(after)
	if err != nil {
		return nil, false, err
	}

	// Read one sentinel row to report whether another page follows.
	positions, err := filesAfter[Position](tree, cursor, limit+1, func(db *gorm.DB) *gorm.DB {
		return db.Where("health_status IN ?", health)
	})
	if err != nil {
		return nil, false, err
	}
	hasMore := len(positions) > limit
	if hasMore {
		positions = positions[:limit]
	}
	return positions, hasMore, nil
}

// MediaPaths returns a lookup of what a path of the Media is in its record: a copy, a directory above one or
// nothing. The record of a copy that is gone may stand beside a directory of its path, and then the path is
// the copy's. The lookup remembers the directories it found, for a write that asks about every file while it
// holds the Media.
func (l *Library) MediaPaths(ctx context.Context, mediaID int64) func(path string) (exists, directory bool, err error) {
	tree := newPathTree(l.readDB().WithContext(ctx), positionTable, mediaID)
	return func(path string) (exists, directory bool, err error) {
		entries, err := entriesAt[treeRow](tree, "entry.id, entry.is_dir", []string{path}, true)
		if err != nil || len(entries) == 0 {
			return false, false, err
		}
		directory = true
		for _, entry := range entries {
			directory = directory && entry.IsDir
		}
		return true, directory, nil
	}
}
