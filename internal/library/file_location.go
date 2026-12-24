package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// FileLocation is the single current online original of an independently organized File, or a directory
// above one (treeTable). A row is written by its ID once it is known; the unique file_id finds the original of
// a File.
type FileLocation struct {
	ID         int64 `gorm:"primaryKey;autoIncrement" json:"-"`
	LocationID int64 `gorm:"not null;index:idx_file_locations_parent_name,unique,priority:1" json:"location_id"`

	// ParentID, Name and Path place the row, and change only together. A backup holds the path alone, from
	// which an import derives the rest with the directories.
	ParentID int64  `gorm:"not null;default:0;index:idx_file_locations_parent_name,unique,priority:2" json:"-"`
	Name     string `gorm:"type:varchar(255);not null;index:idx_file_locations_parent_name,unique,priority:3" json:"-"`
	Path     string `gorm:"type:varchar(4096);not null" json:"path"`
	IsDir    bool   `gorm:"not null;default:false;index:idx_file_locations_parent_name,unique,priority:4" json:"-"`

	// Signature is empty until the content is read.
	Signature []byte `gorm:"type:varbinary(256);index:idx_file_locations_signature" json:"signature"`
	Size      int64  `json:"size"`
	Mode      uint32 `json:"mode"`
	MtimeNS   int64  `json:"mtime_ns,string"`

	// FileID is the File this is the original of. A directory has none, so zero is stored as NULL.
	FileID int64 `gorm:"default:(-);uniqueIndex:idx_file_locations_file" json:"file_id"`
}

// originalTable places the originals of a Location.
var originalTable = &treeTable{name: "file_locations", owner: "location_id", create: createOriginalDirectories}

func createOriginalDirectories(tx *gorm.DB, locationID int64, directories []*treeRow) error {
	// Originals are recorded one row at a time, so their directories are too. SQLite keeps what a statement may
	// have to undo in memory; one with many rows makes it use a file instead, for every later statement of the
	// transaction as well.
	for _, directory := range directories {
		original := &FileLocation{LocationID: locationID, ParentID: directory.ParentID, Name: directory.Name,
			Path: directory.Path, IsDir: true, Mode: directoryMode}
		if err := tx.Session(&gorm.Session{}).Create(original).Error; err != nil {
			return err
		}
		directory.ID = original.ID
	}
	return nil
}

func (p *FileLocation) treeRow() treeRow {
	return treeRow{ID: p.ID, ParentID: p.ParentID, Name: p.Name, Path: p.Path, IsDir: p.IsDir}
}

func (p *FileLocation) BeforeSave(*gorm.DB) error {
	if p.IsDir {
		return nil
	}
	if p.FileID <= 0 || p.LocationID <= 0 {
		return fmt.Errorf("original requires a File and Location")
	}
	if err := entity.ValidateRelativePath(p.Path); err != nil {
		return err
	}
	p.Signature = nullableSignature(p.Signature)
	return nil
}

// BeforeCreate places an original that is created by its path alone, with the directories above it. Work on
// many originals places them together before it creates them.
func (p *FileLocation) BeforeCreate(tx *gorm.DB) error {
	if p.Name != "" {
		return nil
	}
	tree := newPathTree(tx.Session(&gorm.Session{NewDB: true}), originalTable, p.LocationID)
	if err := tree.ensure([]string{p.Path}); err != nil {
		return err
	}
	p.ParentID, p.Name = tree.place(p.Path)
	return nil
}

func nullableSignature(value []byte) []byte {
	if len(value) == 0 {
		return nil
	}
	return value
}

// GetFileLocationAtPath returns the original at a path of a Location, or nil.
func (l *Library) GetFileLocationAtPath(ctx context.Context, locationID int64, relative string) (*FileLocation, error) {
	originals, err := l.ReadFileOriginalsAt(ctx, locationID, []string{relative})
	if err != nil {
		return nil, err
	}
	return originals[relative], nil
}

// ReadFileOriginalsAt resolves one live page's optional associations.
func (l *Library) ReadFileOriginalsAt(ctx context.Context, locationID int64, paths []string) (map[string]*FileLocation, error) {
	return originalsAt(newPathTree(l.readDB().WithContext(ctx), originalTable, locationID), paths)
}

// OriginalPaths is a ReadFileOriginalsAt for one Location that remembers directories from one call to the next, for
// a caller that asks for many paths in order. A directory removed or moved meanwhile looks like one without
// originals; a publication reads the paths again in its own transaction.
type OriginalPaths struct {
	lib  *Library
	tree *pathTree
}

// OriginalPaths returns the lookup of a Location's originals, which one goroutine uses at a time.
func (l *Library) OriginalPaths(locationID int64) *OriginalPaths {
	return &OriginalPaths{lib: l, tree: newPathTree(l.readDB(), originalTable, locationID)}
}

// Read returns the originals at paths by path.
func (p *OriginalPaths) Read(ctx context.Context, paths []string) (map[string]*FileLocation, error) {
	p.tree.db = p.lib.readDB().WithContext(ctx)
	return originalsAt(p.tree, paths)
}

// lookupColumns are the columns of an original that a lookup by path reads for every file of a Scan. The path
// already says the place, so parent_id and name are left out.
const lookupColumns = "entry.id, entry.location_id, entry.path, entry.signature, entry.size, entry.mode, entry.mtime_ns, entry.file_id"

func originalsAt(tree *pathTree, paths []string) (map[string]*FileLocation, error) {
	found, err := entriesAt[FileLocation](tree, lookupColumns, paths, false)
	if err != nil {
		return nil, err
	}
	originals := make(map[string]*FileLocation, len(found))
	for _, original := range found {
		originals[original.Path] = original
	}
	return originals, nil
}

// retireOriginals relinquishes both executable associations and their continuity evidence.
// Scan absence intentionally retains tracking and therefore uses deleteOriginals alone.
func retireOriginals(tx *gorm.DB, fileIDs []int64) error {
	for batch := range slices.Chunk(fileIDs, publicationBatch) {
		if err := tx.Where("file_id IN ?", batch).Delete(&FileTrackingKey{}).Error; err != nil {
			return err
		}
		var originals []*FileLocation
		if err := tx.Select("id", "parent_id").Where("file_id IN ?", batch).Find(&originals).Error; err != nil {
			return err
		}
		if err := deleteOriginals(tx, originals); err != nil {
			return err
		}
	}
	return nil
}

// deleteOriginals deletes originals, read with their directories, and the directories this leaves empty. The
// transaction holds the lock of their Location or is exclusive.
func deleteOriginals(tx *gorm.DB, originals []*FileLocation) error {
	if len(originals) == 0 {
		return nil
	}
	ids, directories := make([]int64, 0, len(originals)), make([]int64, 0, len(originals))
	for _, original := range originals {
		ids, directories = append(ids, original.ID), append(directories, original.ParentID)
	}
	if err := tx.Where("id IN ?", ids).Delete(&FileLocation{}).Error; err != nil {
		return fmt.Errorf("delete originals failed, %w", err)
	}
	_, err := originalTable.removeEmpty(tx, directories)
	return err
}

// contentHash is the SHA-256 a version-1 signature names; nil for any other signature.
func contentHash(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}
