package library

import (
	"context"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

const (
	batchSize = 100
)

type Library struct {
	db     *gorm.DB
	reader *gorm.DB
	work   string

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
	if err := l.db.AutoMigrate(ModelFile, ModelFileTag, ModelMedia, ModelPosition, &Location{},
		&FileLocation{}, &FileVersion{}, &FileVersionArchive{}, &FileTrackingKey{}); err != nil {
		return err
	}
	return createPathIndexes(l.db)
}

// TrimResult reports the rows one trim removed, or would remove under a dry run.
type TrimResult struct {
	Positions int64
	Files     int64
}

// Trim removes orphan inventory and unversioned Files. Version history requires explicit deletion.
// A dry run counts the same rows without deleting any of them.
func (l *Library) Trim(ctx context.Context, position, file, dryRun bool) (*TrimResult, error) {
	result := new(TrimResult)
	err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		*result = TrimResult{}
		if position {
			orphans := func() *gorm.DB {
				media := tx.Model(ModelMedia).Select("1").Where("media.id = positions.media_id")
				return tx.Model(ModelPosition).Where("NOT EXISTS (?)", media)
			}
			if dryRun {
				if err := orphans().Count(&result.Positions).Error; err != nil {
					return err
				}
			} else if deleted := orphans().Delete(ModelPosition); deleted.Error != nil {
				return deleted.Error
			} else {
				result.Positions = deleted.RowsAffected
			}
		}
		if !file {
			return nil
		}

		// Page by immutable File identity so a dry run and the real trim walk the same rows.
		var after int64
		for {
			var ids []int64
			originals := tx.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id")
			versions := tx.Model(&FileVersion{}).Select("1").Where("file_versions.file_id = files.id")
			if err := tx.Model(ModelFile).Where("id > ? AND kind = ?", after, entity.FileKind_FILE_KIND_REGULAR).
				Where("NOT EXISTS (?)", originals).Where("NOT EXISTS (?)", versions).
				Order("id").Limit(batchSize).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				return nil
			}
			result.Files += int64(len(ids))
			if !dryRun {
				if err := deleteFileRows(ctx, tx, ids); err != nil {
					return err
				}
			}
			after = ids[len(ids)-1]
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
