package library

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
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

	switch result.Kind {
	case entity.FileOperationKind_FILE_OPERATION_KIND_MOVE:
		// Only the primitive's successfully moved source is remapped. In particular,
		// a directory merge never discards pre-existing target associations.
		return l.publishOperationOriginals(ctx, result, func(tx *gorm.DB, originals []*FileLocation) error {
			return moveOperationOriginals(tx, result, originals)
		})
	case entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE:
		// Whole-directory recycling relinquishes every known descendant, retaining logical identities and history.
		return l.publishOperationOriginals(ctx, result, func(tx *gorm.DB, originals []*FileLocation) error {
			ids := make([]int64, 0, len(originals))
			for _, original := range originals {
				ids = append(ids, original.FileID)
			}
			return retireOriginals(tx, ids)
		})
	default:
		// A created directory alters no original; a copied object never inherits organization.
		db := l.db.WithContext(ctx)
		var location Location
		if err := db.First(&location, result.LocationID).Error; err != nil {
			return err
		}
		return db.Save(&location).Error
	}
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
		var location Location
		if err := tx.First(&location, locationID).Error; err != nil {
			return err
		}
		var ids []int64
		for _, source := range sources {
			var below []int64
			if err := tx.Model(&FileLocation{}).Where("location_id = ? AND path >= ? AND path < ?", locationID, source, source+"0").
				Where("path = ? OR path >= ?", source, source+"/").Pluck("file_id", &below).Error; err != nil {
				return err
			}
			ids = append(ids, below...)
		}
		if err := retireOriginals(tx, ids); err != nil {
			return err
		}
		return tx.Save(&location).Error
	})
}

// publishOperationOriginals applies one primitive to the originals below its source in bounded
// batches, each with the Location revision in its own transaction. Each batch takes the first
// originals still below the source; published ones leave it, so the path range needs no cursor. A
// failed batch leaves the earlier ones published and the request reports publication pending;
// publishing the same operation again continues with the originals still below the source.
func (l *Library) publishOperationOriginals(ctx context.Context, result *FileOperation, apply func(*gorm.DB, []*FileLocation) error) error {
	// One index range holds the source and its subtree; SQL LIKE escaping cannot broaden it.
	for first := true; ; first = false {
		var count int
		err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
			var location Location
			if err := tx.First(&location, result.LocationID).Error; err != nil {
				return err
			}
			var originals []*FileLocation
			if err := tx.Where("location_id = ? AND path >= ? AND path < ?", result.LocationID, result.SourcePath, result.SourcePath+"0").
				Where("path = ? OR path >= ?", result.SourcePath, result.SourcePath+"/").
				Order("path").Limit(publicationBatch).Find(&originals).Error; err != nil {
				return err
			}
			count = len(originals)
			// The first batch publishes the revision even when no original lies below the source.
			if count == 0 && !first {
				return nil
			}
			if err := apply(tx, originals); err != nil {
				return err
			}
			return tx.Save(&location).Error
		})
		if err != nil || count < publicationBatch {
			return err
		}
	}
}

func moveOperationOriginals(tx *gorm.DB, result *FileOperation, originals []*FileLocation) error {
	if len(originals) == 0 {
		return nil
	}
	paths := make([]string, 0, len(originals))
	ids := make([]int64, 0, len(originals))
	for _, original := range originals {
		original.Path = result.TargetPath + strings.TrimPrefix(original.Path, result.SourcePath)
		paths, ids = append(paths, original.Path), append(ids, original.FileID)
	}
	// Retire only the observed destination slots actually replaced by these moved entries;
	// neighboring entries in a merged directory keep their associations.
	if err := tx.Where("location_id = ? AND path IN ? AND file_id NOT IN ?", result.LocationID, paths, ids).Delete(&FileLocation{}).Error; err != nil {
		return err
	}
	// Only the path changes; the other index entries of a moved original stay as they are.
	for _, original := range originals {
		if err := tx.Model(original).Select("path", "parent_path").Updates(original).Error; err != nil {
			return fmt.Errorf("move original reference failed, %w", err)
		}
	}
	return nil
}

// retireOriginals relinquishes both executable associations and their continuity evidence.
// Scan absence intentionally retains tracking and therefore does not use this primitive.
func retireOriginals(tx *gorm.DB, ids []int64) error {
	for batch := range slices.Chunk(ids, batchSize) {
		for _, model := range []any{&FileTrackingKey{}, &FileLocation{}} {
			if err := tx.Where("file_id IN ?", batch).Delete(model).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
