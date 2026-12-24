package library

import (
	"context"
	"errors"

	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// replaceCatalog runs one import replacement. A real import applies it in a single exclusive
// transaction, transact, so invalid input leaves the Library unchanged. A dry run applies the same
// replacement to an empty staging Catalog of the current schema and discards it, so it holds
// no Catalog writer and reports exactly what the real import would. The staging Catalog is
// private, so the dry run applies it in one transaction that it rolls back instead of committing
// each record.
//
// The validators read only the imported records plus the retained Position owners, which
// the dry run snapshots from the live Catalog on its reader. Groups the import leaves in
// place are never revalidated by it, so the staging Catalog starts empty. The staging
// Catalog is SQLite for every Catalog dialect: the checks are dialect-independent queries,
// and a PostgreSQL Catalog's required collation gives names the same binary semantics.
func (l *Library) replaceCatalog(ctx context.Context, included map[string]struct{}, dryRun bool,
	transact func(*gorm.DB, func(*gorm.DB) error) error, apply func(tx *gorm.DB, owners map[int64]*Media) error) (rerr error) {
	if !dryRun {
		return transact(l.db.WithContext(ctx), func(tx *gorm.DB) error {
			owners, err := retainedImportMedia(tx, included)
			if err != nil {
				return err
			}
			return apply(tx, owners)
		})
	}

	owners, err := retainedImportMedia(l.readDB().WithContext(ctx), included)
	if err != nil {
		return err
	}
	stage, err := resource.OpenTemporaryDB(l.work, "yatm-import-dryrun-")
	if err != nil {
		return err
	}
	defer func() { rerr = errors.Join(rerr, stage.Close()) }()
	if err := (&Library{db: stage.DB}).AutoMigrate(); err != nil {
		return err
	}
	return stage.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := apply(tx, owners); err != nil {
			return err
		}
		return ErrImportDryRun
	})
}

// sequencedTables have IDs that the database gives, and that an import writes itself. An import continues
// their sequences after its records and before it derives rows from them.
var sequencedTables = []string{"files", "file_versions", "locations", "media", "media_series", "parity_shards", "positions"}
