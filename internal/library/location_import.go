package library

import (
	"context"
	"fmt"
	"io/fs"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

func invalidateLocationImport(tx *gorm.DB) error {
	for _, model := range []any{&FileTrackingKey{}, &FileLocation{}} {
		if err := clearImportedModel(tx, model, "online associations"); err != nil {
			return err
		}
	}
	var after int64
	for {
		var sources []*Location
		if err := tx.Where("id > ?", after).Order("id").Limit(batchSize).Find(&sources).Error; err != nil {
			return err
		}
		if len(sources) == 0 {
			return nil
		}
		for _, source := range sources {
			if err := tx.Save(source).Error; err != nil {
				return err
			}
		}
		after = sources[len(sources)-1].ID
	}
}

// validateCatalogImport checks references after all record groups, including arbitrarily ordered input.
func validateCatalogImport(ctx context.Context, tx *gorm.DB) error {
	// Validate references after arbitrarily ordered records have all been inserted.
	checks := []struct {
		model     any
		joins     string
		condition string
		label     string
		args      []any
	}{
		{&FileVersion{}, "LEFT JOIN files ON files.id = file_versions.file_id", "files.id IS NULL OR files.kind != ?", "FileVersion owner", []any{entity.FileKind_FILE_KIND_REGULAR}},
		{&FileVersionArchive{}, "LEFT JOIN file_versions ON file_versions.id = file_version_archives.version_id", "file_versions.id IS NULL", "archive observation version", nil},
		{&FileLocation{}, "LEFT JOIN files ON files.id = file_locations.file_id LEFT JOIN locations ON locations.id = file_locations.location_id", "locations.id IS NULL OR NOT file_locations.is_dir AND (files.id IS NULL OR files.kind != ?)", "original reference", []any{entity.FileKind_FILE_KIND_REGULAR}},
		{&FileTrackingKey{}, "LEFT JOIN files ON files.id = file_tracking_keys.file_id", "files.id IS NULL OR files.kind != ?", "tracking reference", []any{entity.FileKind_FILE_KIND_REGULAR}},
		{&Position{}, "LEFT JOIN media ON media.id = positions.media_id", "media.id IS NULL", "Position Media reference", nil},
		{&Media{}, "LEFT JOIN media_series ON media_series.id = media.series_id", "media.series_id IS NOT NULL AND media_series.id IS NULL", "Media series reference", nil},
		{&ParityShard{}, "LEFT JOIN media_series ON media_series.id = parity_shards.series_id LEFT JOIN media ON media.id = parity_shards.media_id",
			"media_series.id IS NULL OR media.id IS NULL OR media.series_id IS NULL OR media.series_id <> parity_shards.series_id", "parity shard reference", nil},
	}
	for _, check := range checks {
		var count int64
		if err := tx.WithContext(ctx).Model(check.model).Joins(check.joins).Where(check.condition, check.args...).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("invalid imported %s (%d rows)", check.label, count)
		}
	}

	// Original facts must be those of a file.
	var after int64
	for {
		var originals []*FileLocation
		if err := tx.WithContext(ctx).Where("file_id > ?", after).Order("file_id").Limit(batchSize).Find(&originals).Error; err != nil {
			return err
		}
		if len(originals) == 0 {
			break
		}
		for _, original := range originals {
			if original.Size < 0 || !fs.FileMode(original.Mode).IsRegular() {
				return fmt.Errorf("invalid original facts for File %d", original.FileID)
			}
			if strings.Count(original.Path, "/") >= entity.MaxPathDepth {
				return fmt.Errorf("original path is too deep")
			}
		}
		after = originals[len(originals)-1].FileID
	}

	// Logical tree validity is separate from physical original-path validity.
	return validateImportedTree(ctx, tx)
}

// validateImportedTree requires that every File is reached from the root through directories, within the depth bound.
// Row insertion already validated each name as one path component.
func validateImportedTree(ctx context.Context, tx *gorm.DB) error {
	var files, reached int64
	if err := tx.WithContext(ctx).Model(ModelFile).Count(&files).Error; err != nil {
		return err
	}
	if err := tx.WithContext(ctx).Raw(`WITH RECURSIVE tree(id, kind, ancestors) AS (
	SELECT id, kind, 0 FROM files WHERE parent_id = 0
	UNION ALL SELECT files.id, files.kind, tree.ancestors + 1 FROM files JOIN tree ON files.parent_id = tree.id
		WHERE tree.kind = ? AND tree.ancestors < ?
) SELECT COUNT(*) FROM tree`, entity.FileKind_FILE_KIND_DIRECTORY, maxFilePathDepth).Scan(&reached).Error; err != nil {
		return fmt.Errorf("read imported File tree failed, %w", err)
	}
	if reached != files {
		return fmt.Errorf("imported File tree has a parent that is missing or not a directory, a cycle or excessive depth (%d Files)", files-reached)
	}
	return nil
}
