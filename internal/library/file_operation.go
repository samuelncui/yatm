package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

// FileOperation describes a completed physical mutation whose original references need updating.
type FileOperation struct {
	LocationID int64
	Kind       entity.FileOperationKind
	SourcePath string
	TargetPath string
}

// PublishFileOperation changes original references without changing logical organization.
// The caller holds the Location gate and has completed and checked the physical mutation.
func (l *Library) PublishFileOperation(ctx context.Context, result *FileOperation) error {
	if result == nil || result.LocationID <= 0 {
		return fmt.Errorf("file operation publication is incomplete")
	}
	switch result.Kind {
	case entity.FileOperationKind_FILE_OPERATION_KIND_MOVE:
		if result.SourcePath == "" || result.TargetPath == "" || result.SourcePath == result.TargetPath {
			return fmt.Errorf("file operation source and target must be distinct non-root paths")
		}
	case entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE:
		if result.SourcePath == "" {
			return fmt.Errorf("removal requires a non-root source")
		}
		if result.TargetPath != "" && !strings.HasPrefix(result.TargetPath, LocationTrashDirectory+"/") {
			return fmt.Errorf("removal output must be inside Trash")
		}
	case entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR:
		if result.SourcePath != "" || result.TargetPath == "" {
			return fmt.Errorf("mkdir requires a non-root target only")
		}
	default:
		return fmt.Errorf("unsupported file operation publication")
	}
	if result.SourcePath != "" {
		if err := entity.ValidateRelativePath(result.SourcePath); err != nil {
			return err
		}
	}
	if result.TargetPath != "" {
		if err := entity.ValidateRelativePath(result.TargetPath); err != nil {
			return err
		}
	}

	db := l.db.WithContext(ctx)
	switch result.Kind {
	case entity.FileOperationKind_FILE_OPERATION_KIND_MOVE:
		// A directory's row and every path below it say the same place, so they change in one transaction.
		return resource.WriteTransaction(db, func(tx *gorm.DB) error {
			return changeOriginals(tx, result.LocationID, func() error { return moveOriginals(tx, result) })
		})
	case entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE:
		// Whole-directory recycling relinquishes every known descendant, retaining logical identities and
		// history. Each batch takes the next originals still below the source in a transaction of its own: a
		// failed one leaves the earlier ones published and the request reports publication pending, and
		// publishing the same operation again continues.
		for more := true; more; {
			if err := resource.WriteTransaction(db, func(tx *gorm.DB) error {
				return changeOriginals(tx, result.LocationID, func() error {
					ids, err := originalFilesAt(tx, result.LocationID, result.SourcePath, publicationBatch)
					more = len(ids) == publicationBatch
					if err != nil {
						return err
					}
					return retireOriginals(tx, ids)
				})
			}); err != nil {
				return err
			}
		}
		return nil
	default:
		// A created directory alters no original; a copied object never inherits organization.
		return resource.WriteTransaction(db, func(tx *gorm.DB) error {
			return changeOriginals(tx, result.LocationID, func() error { return nil })
		})
	}
}

// changeOriginals runs a change of a Location's originals and publishes its revision with it.
func changeOriginals(tx *gorm.DB, locationID int64, change func() error) error {
	var location Location
	if err := lockRow(tx).First(&location, locationID).Error; err != nil {
		return err
	}
	if err := change(); err != nil {
		return err
	}
	return tx.Save(&location).Error
}

// PublishRemovals publishes several completed removals in one Location together: one transaction
// relinquishes the originals at and below every source, retaining logical identities and history,
// and saves the Location revision once. The caller holds the Location gate, has completed every
// removal and bounds the batch; a failure publishes none of it.
func (l *Library) PublishRemovals(ctx context.Context, locationID int64, sources []string) error {
	if locationID <= 0 || len(sources) == 0 {
		return fmt.Errorf("removal publication is incomplete")
	}
	for _, source := range sources {
		if source == "" {
			return fmt.Errorf("removal requires a non-root source")
		}
		if err := entity.ValidateRelativePath(source); err != nil {
			return err
		}
	}
	return resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		return changeOriginals(tx, locationID, func() error {
			var ids []int64
			for _, source := range sources {
				below, err := originalFilesAt(tx, locationID, source, 0)
				if err != nil {
					return err
				}
				ids = append(ids, below...)
			}
			return retireOriginals(tx, ids)
		})
	})
}

// errEnoughOriginals ends a walk that found as many originals as it was asked for.
var errEnoughOriginals = errors.New("enough originals")

// originalFilesAt returns the Files whose originals are recorded at a path of a Location, as the file and below
// the directory there: all of them, or the first ones up to a limit that is not 0.
func originalFilesAt(tx *gorm.DB, locationID int64, path string, limit int) ([]int64, error) {
	tree := newPathTree(tx, originalTable, locationID)
	entries, err := entriesAt[FileLocation](tree, "entry.id, entry.file_id, entry.is_dir", []string{path}, true)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, entry := range entries {
		if !entry.IsDir {
			ids = append(ids, entry.FileID)
			continue
		}
		if err := walkBelow(tree, entry.ID, nil, func(originals []*FileLocation) error {
			for _, original := range originals {
				ids = append(ids, original.FileID)
				if len(ids) == limit {
					return errEnoughOriginals
				}
			}
			return nil
		}); err != nil && !errors.Is(err, errEnoughOriginals) {
			return nil, err
		}
	}
	return ids, nil
}

// moveOriginals moves what the Location has at the source of a move to its target: a file, or a directory with
// everything below it. The move itself found nothing in the way, so an original recorded at the path of a moved
// one is gone: it gives way, while its neighbors in a directory both had stay. A path can be recorded as a file
// and as a directory, and then both move.
func moveOriginals(tx *gorm.DB, result *FileOperation) error {
	tree := newPathTree(tx, originalTable, result.LocationID)
	entries, err := entriesAt[treeRow](tree, "entry.id, entry.parent_id, entry.path, entry.is_dir", []string{result.SourcePath}, true)
	if err != nil || len(entries) == 0 {
		return err
	}
	if err := tree.ensure([]string{result.TargetPath}); err != nil {
		return err
	}
	held, err := entriesAt[treeRow](tree, "entry.id, entry.is_dir", []string{result.TargetPath}, true)
	if err != nil {
		return err
	}
	parentID, name := tree.place(result.TargetPath)
	for _, entry := range entries {
		var occupant int64
		for _, other := range held {
			if other.IsDir == entry.IsDir {
				occupant = other.ID
			}
		}
		target := result.TargetPath
		if entry.IsDir {
			target += "/"
		}

		// A directory joins the one at the target.
		if entry.IsDir && occupant != 0 {
			if err := joinDirectories(tx, result.LocationID, entry, &treeRow{ID: occupant, Path: target}); err != nil {
				return err
			}
			continue
		}

		// Otherwise the row takes the place, and the paths below a directory follow it.
		if occupant != 0 {
			if err := tx.Delete(&FileLocation{}, occupant).Error; err != nil {
				return fmt.Errorf("release original failed, %w", err)
			}
		}
		if err := tx.Model(&FileLocation{ID: entry.ID}).UpdateColumns(map[string]any{
			"parent_id": parentID, "name": name, "path": target}).Error; err != nil {
			return fmt.Errorf("move original reference failed, %w", err)
		}
		if !entry.IsDir {
			continue
		}
		if err := renamePathsBelow(tx, result.LocationID, []int64{entry.ID}, entry.Path, target); err != nil {
			return err
		}
	}
	_, err = originalTable.removeEmpty(tx, []int64{entries[0].ParentID})
	return err
}

// joinDirectories moves everything below the directory source to the directory target and deletes source.
func joinDirectories(tx *gorm.DB, locationID int64, source, target *treeRow) error {
	// Find the names that both have.
	var equal []struct {
		SourceID, TargetID int64
		Name               string
		IsDir              bool
	}
	if err := tx.Table("file_locations AS moved").Select("moved.id AS source_id, held.id AS target_id, moved.name, moved.is_dir").
		Joins("JOIN file_locations AS held ON held.location_id = moved.location_id AND held.parent_id = ? AND held.name = moved.name AND held.is_dir = moved.is_dir", target.ID).
		Where("moved.location_id = ? AND moved.parent_id = ?", locationID, source.ID).Scan(&equal).Error; err != nil {
		return fmt.Errorf("find originals of equal names failed, %w", err)
	}
	var occupants []int64
	for _, pair := range equal {
		if !pair.IsDir {
			occupants = append(occupants, pair.TargetID)
			continue
		}
		if err := joinDirectories(tx, locationID, &treeRow{ID: pair.SourceID, Path: source.Path + pair.Name + "/"},
			&treeRow{ID: pair.TargetID, Path: target.Path + pair.Name + "/"}); err != nil {
			return err
		}
	}
	for batch := range slices.Chunk(occupants, publicationBatch) {
		if err := tx.Where("id IN ?", batch).Delete(&FileLocation{}).Error; err != nil {
			return fmt.Errorf("release originals failed, %w", err)
		}
	}

	// Everything left below the source has a name of its own at the target.
	directories, err := directoriesBelow(tx, locationID, []int64{source.ID})
	if err != nil {
		return err
	}
	if err := renamePaths(tx, locationID, []int64{source.ID}, source.Path, target.Path, map[string]any{"parent_id": target.ID}); err != nil {
		return err
	}
	if err := renamePathsBelow(tx, locationID, directories, source.Path, target.Path); err != nil {
		return err
	}
	return tx.Delete(&FileLocation{}, source.ID).Error
}

// renamePathsBelow gives everything below directories the path that follows from the new prefix of theirs, one
// level after the other. No index holds a path, so this changes the rows alone.
func renamePathsBelow(tx *gorm.DB, locationID int64, directories []int64, from, to string) error {
	for len(directories) > 0 {
		var next []int64
		for batch := range slices.Chunk(directories, treeDirectoryBatch) {
			below, err := directoriesBelow(tx, locationID, batch)
			if err != nil {
				return err
			}
			next = append(next, below...)
			if err := renamePaths(tx, locationID, batch, from, to, map[string]any{}); err != nil {
				return err
			}
		}
		directories = next
	}
	return nil
}

// renamePaths replaces the prefix from of the paths of the children of directories by to, together with the
// given changes.
func renamePaths(tx *gorm.DB, locationID int64, directories []int64, from, to string, changes map[string]any) error {
	children := tx.Model(&FileLocation{}).Where("location_id = ? AND parent_id IN ?", locationID, directories).Session(&gorm.Session{})
	if growth := len(to) - len(from); growth > 0 {
		// The longest one is asked for, not whether there is a longer one: PostgreSQL takes that for likely and
		// reads the table until it finds one.
		var longest int
		if err := children.Select("COALESCE(MAX(OCTET_LENGTH(path)), 0)").Scan(&longest).Error; err != nil {
			return fmt.Errorf("measure moved paths failed, %w", err)
		}
		if longest+growth > entity.MaxPathBytes {
			return usertext.With(fmt.Errorf("path exceeds %d bytes after the move, directory=%q bytes=%d", entity.MaxPathBytes, to, longest+growth), "A path becomes longer than %d bytes after this move. Use shorter directory names.", entity.MaxPathBytes)
		}
	}

	// SQL counts the characters of a text, not its bytes.
	changes["path"] = gorm.Expr("? || SUBSTR(path, ?)", to, utf8.RuneCountInString(from)+1)
	if err := children.UpdateColumns(changes).Error; err != nil {
		return fmt.Errorf("move original references failed, %w", err)
	}
	return nil
}

func directoriesBelow(tx *gorm.DB, locationID int64, directories []int64) ([]int64, error) {
	var ids []int64
	if err := tx.Model(&FileLocation{}).Where("location_id = ? AND parent_id IN ? AND is_dir = ?", locationID, directories, true).
		Order("id").Pluck("id", &ids).Error; err != nil {
		return nil, fmt.Errorf("list directories of originals failed, %w", err)
	}
	return ids, nil
}
