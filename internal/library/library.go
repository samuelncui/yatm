package library

import (
	"context"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

const (
	batchSize = 100
	// deleteBatch bounds the rows one Trim or Location deletion write removes.
	deleteBatch = 1000
)

type Library struct {
	db     *gorm.DB
	reader *gorm.DB
	work   string

	// locationRoots serializes a check of a Location's root path with the write that follows it.
	locationRoots sync.Mutex

	// settings reads the Library Settings group on the Library's own connection; settingsAt
	// reads it on a transaction. Both are nil for a Library without a Settings source.
	settings   func(context.Context) (*entity.LibrarySettings, error)
	settingsAt LibrarySettings
}

// LibrarySettings returns a reader of the Library Settings group. A nil tx reads on the
// Settings owner's own connection; otherwise the reader is bound to that transaction.
type LibrarySettings func(tx *gorm.DB) func(context.Context) (*entity.LibrarySettings, error)

// New builds a Library without a Settings source; File scope resolution uses the group default.
func New(db *gorm.DB) *Library {
	return &Library{db: db}
}

// NewWithSettings binds Library request preferences to the Settings owner's Library group.
func NewWithSettings(db *gorm.DB, settings LibrarySettings) *Library {
	return withSettings(&Library{db: db}, settings)
}

// NewWithCatalog uses the Catalog's explicit read and write connection owners.
func NewWithCatalog(write, read *gorm.DB, settings LibrarySettings) *Library {
	return withSettings(&Library{db: write, reader: read}, settings)
}

func withSettings(l *Library, settings LibrarySettings) *Library {
	if settings != nil {
		l.settings, l.settingsAt = settings(nil), settings
	}
	return l
}

// transactionView returns a Library over tx whose Settings reads use the same transaction.
func (l *Library) transactionView(tx *gorm.DB) *Library {
	view := &Library{db: tx, settingsAt: l.settingsAt}
	if l.settingsAt != nil {
		view.settings = l.settingsAt(tx)
	}
	return view
}

// readDB keeps transaction-scoped Library values on their transaction handle.
func (l *Library) readDB() *gorm.DB {
	if l.reader != nil {
		return l.reader
	}
	return l.db
}

func (l *Library) AutoMigrate() error {
	// Reject unsupported stores before AutoMigrate can change their schema.
	if err := dataformat.InitializeCatalog(l.db); err != nil {
		return err
	}
	// Organization, originals and saved content have separate authoritative records.
	return l.db.AutoMigrate(ModelFile, ModelFileTag, ModelMedia, ModelPosition, &Location{},
		&FileLocation{}, &FileVersion{}, &FileVersionArchive{}, &FileTrackingKey{}, &MediaSeries{}, &ParityShard{})
}

// TrimResult reports the rows one trim removed, or would remove under a dry run.
type TrimResult struct {
	Positions int64
	Files     int64
}

// Trim removes orphan inventory and unversioned Files. Version history requires explicit deletion.
// A dry run counts the same rows on the reader pool without deleting any of them.
// A real trim selects each bounded batch on the reader pool and deletes it by ID as one write; every
// batch leaves a valid state, so a repeat continues from it.
func (l *Library) Trim(ctx context.Context, position, file, dryRun bool) (*TrimResult, error) {
	result := new(TrimResult)
	if position {
		if dryRun {
			if err := l.orphanPositions(l.readDB().WithContext(ctx)).Count(&result.Positions).Error; err != nil {
				return nil, err
			}
		}
		for !dryRun {
			var ids []int64
			if err := l.orphanPositions(l.readDB().WithContext(ctx)).Order("positions.id").Limit(deleteBatch).Pluck("positions.id", &ids).Error; err != nil {
				return nil, err
			}
			if len(ids) == 0 {
				break
			}
			removed := l.db.WithContext(ctx).Where("id IN ?", ids).Delete(ModelPosition)
			if removed.Error != nil {
				return nil, removed.Error
			}
			if removed.RowsAffected == 0 {
				break
			}
			result.Positions += removed.RowsAffected
		}
	}
	if !file {
		return result, nil
	}

	// Page by immutable File identity so a dry run and the real trim walk the same rows.
	var after int64
	for {
		var ids []int64
		if err := unsavedFiles(l.readDB().WithContext(ctx)).Where("id > ?", after).
			Order("id").Limit(deleteBatch).Pluck("id", &ids).Error; err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return result, nil
		}
		after = ids[len(ids)-1]
		if dryRun {
			result.Files += int64(len(ids))
			continue
		}

		// A running Archive can save a selected File after the selection, such as the raw input it
		// publishes; that File and its new version stay.
		var removed int64
		if err := resource.ExclusiveTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
			var unsaved []int64
			if err := unsavedFiles(tx).Where("id IN ?", ids).Pluck("id", &unsaved).Error; err != nil {
				return err
			}
			removed = int64(len(unsaved))
			return deleteFileRows(ctx, tx, unsaved)
		}); err != nil {
			return nil, err
		}
		result.Files += removed
	}
}

// unsavedFiles selects the regular Files having neither an original nor a saved version.
func unsavedFiles(db *gorm.DB) *gorm.DB {
	originals := db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id")
	versions := db.Model(&FileVersion{}).Select("1").Where("file_versions.file_id = files.id")
	return db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).
		Where("NOT EXISTS (?)", originals).Where("NOT EXISTS (?)", versions)
}

func (l *Library) orphanPositions(db *gorm.DB) *gorm.DB {
	media := db.Model(ModelMedia).Select("1").Where("media.id = positions.media_id")
	return db.Model(ModelPosition).Where("NOT EXISTS (?)", media)
}
