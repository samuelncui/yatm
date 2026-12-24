package library

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// PublishAnalyzed publishes successful observed ranges without replacing unobserved originals.
// The caller validates the complete observed ranges; absent names the originals they no longer
// contain. Leaving out of absent every File the manifest records at another path keeps that File's
// original through an interrupted publication. published, when set, receives the originals of
// each committed manifest batch in manifest order.
func (l *Library) PublishAnalyzed(ctx context.Context, locationID int64, manifest, absent ObservationManifest, published func([]*FileLocation) error) (*Location, error) {
	return l.publishObservations(ctx, locationID, manifest, absent, published)
}

// PublishSelectedObservations admits a complete live selection without recording a Location analysis.
// The caller holds the Location gate and validates files and directory membership before publication.
func (l *Library) PublishSelectedObservations(ctx context.Context, locationID int64, manifest ObservationManifest, published func([]*FileLocation) error) (*Location, error) {
	return l.publishObservations(ctx, locationID, manifest, nil, published)
}

// publishObservations commits bounded batches, each its own transaction: first the absent
// originals, then the manifest. A matched File's original moves to its observed path in the
// statement that records it there, so whichever batch fails, the File keeps an original at its old
// or its new path; the committed batches stay, and publishing the same observations again
// continues from them. Each committed manifest entry receives its File ID and Signature.
func (l *Library) publishObservations(ctx context.Context, locationID int64, manifest, absent ObservationManifest, published func([]*FileLocation) error) (*Location, error) {
	if manifest == nil {
		return nil, fmt.Errorf("analysis manifest is missing")
	}
	db := l.db.WithContext(ctx)
	location := &Location{}
	if err := db.First(location, locationID).Error; err != nil {
		return nil, fmt.Errorf("publish analysis failed, %w", err)
	}

	// Only a completely observed range can establish absence; organization and tracking survive.
	if absent != nil {
		if err := eachObservationBatch(ctx, absent, func(rows []*ObservedEntry) error {
			paths := make(map[int64]string, len(rows))
			for _, p := range rows {
				if p.FileID <= 0 {
					return fmt.Errorf("absent original identity is missing")
				}
				paths[p.FileID] = p.Path
			}
			ids := slices.Sorted(maps.Keys(paths))
			return resource.WriteTransaction(db, func(tx *gorm.DB) error {
				var current Location
				if err := lockRow(tx).First(&current, locationID).Error; err != nil {
					return err
				}

				// Only an original still recorded at the path where it is absent goes.
				var originals []*FileLocation
				if err := tx.Select("id", "location_id", "parent_id", "path", "file_id").Where("file_id IN ?", ids).Find(&originals).Error; err != nil {
					return err
				}
				originals = slices.DeleteFunc(originals, func(original *FileLocation) bool {
					return original.LocationID != locationID || original.Path != paths[original.FileID]
				})
				if len(originals) == 0 {
					return nil
				}
				if err := deleteOriginals(tx, originals); err != nil {
					return err
				}
				if err := tx.Save(&current).Error; err != nil {
					return err
				}
				location = &current
				return nil
			})
		}); err != nil {
			return nil, fmt.Errorf("publish analysis failed, %w", err)
		}
	}

	// The runner applies Location Ignore before publishing; authorization belongs to the observing Executor.
	previous := ""
	if err := eachObservationBatch(ctx, manifest, func(rows []*ObservedEntry) error {
		for _, p := range rows {
			// Admission owns the regular-file and path validation.
			if p.IsDir {
				return fmt.Errorf("invalid analysis file facts")
			}
			if p.Path <= previous {
				return fmt.Errorf("analysis manifest is not ordered at %q", p.Path)
			}
			previous = p.Path
		}
		current, results, err := l.publishObservationBatch(ctx, locationID, rows, true)
		if err != nil {
			return err
		}
		location = current
		for i, p := range rows {
			p.FileID, p.Signature = results[i].FileID, results[i].Signature
		}
		if published == nil {
			return nil
		}
		return published(results)
	}); err != nil {
		return nil, fmt.Errorf("publish analysis failed, %w", err)
	}
	return location, nil
}

// eachObservationBatch hands bounded batches of the manifest's entries to use in manifest order.
// It keeps the yielded entries until their batch is used.
func eachObservationBatch(ctx context.Context, manifest ObservationManifest, use func([]*ObservedEntry) error) error {
	rows := make([]*ObservedEntry, 0, publicationBatch)
	if err := manifest(ctx, func(row *ObservedEntry) error {
		if row == nil {
			return fmt.Errorf("invalid analysis file facts")
		}
		rows = append(rows, row)
		if len(rows) < publicationBatch {
			return nil
		}
		err := use(rows)
		rows = rows[:0]
		return err
	}); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	return use(rows)
}
