package scan

import (
	"bytes"
	"context"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// unpublishedFindings are the per-file read failures of original files. Publication skips such a
// file and keeps its existing Library record, so a later successful Scan observes it again.
var unpublishedFindings = []entity.ScanFinding{entity.ScanFinding_SCAN_FINDING_MISSING, entity.ScanFinding_SCAN_FINDING_UNREADABLE}

func (s *locationStage) publish(ctx context.Context, scope *Scope) error {
	// Resolve continuity before publishing the completed observed ranges.
	if err := s.matchRelocations(ctx); err != nil {
		return err
	}

	// Partial ranges still publish their observed and absent originals, in bounded batches.
	_, err := s.exe.Lib().PublishAnalyzed(ctx, s.source.ID, s.manifest(s.source.ID), s.absent(s.source.ID), s.recordPublished(ctx, s.source.ID))
	return err
}

func (r *locationStage) absent(sourceID int64) library.ObservationManifest {
	return func(ctx context.Context, yield func(*library.ObservedEntry) error) error {
		// Only the successfully observed ranges retain REMOVED observations in this manifest.
		var after string
		for {
			var rows []*Item
			if err := r.db.WithContext(ctx).Where("location_id = ? AND path > ? AND matched_change = ?", sourceID, after, entity.ScanChange_SCAN_CHANGE_REMOVED).
				Order("path").Limit(batchSize).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			// A File matched to another observed path keeps its original: publication moves it to
			// that path, or keeps the old one when this Scan could not read the new path. Detaching
			// it here instead would leave it without an original if publication stopped between.
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.MatchedDetail.GetPrior().GetFileId())
			}
			var matched []int64
			// The unary plus keeps SQLite on the File index instead of reading the Location for every page.
			if err := r.db.WithContext(ctx).Model(&Entry{}).Where("+location_id = ? AND matched_file_id IN ?", sourceID, ids).
				Pluck("matched_file_id", &matched).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if slices.Contains(matched, row.MatchedDetail.GetPrior().GetFileId()) {
					continue
				}
				if err := yield(&library.ObservedEntry{FileID: row.MatchedDetail.GetPrior().GetFileId(), Path: row.Path}); err != nil {
					return err
				}
			}
			after = rows[len(rows)-1].Path
		}
	}
}

func (r *locationStage) manifest(sourceID int64) library.ObservationManifest {
	return func(ctx context.Context, yield func(*library.ObservedEntry) error) error {
		// Page the observed Job manifest while the Library publishes it in its own batches.
		var after string
		for {
			var items []*Item
			if err := r.db.WithContext(ctx).Where("location_id = ? AND path > ? AND matched_change != ? AND matched_finding NOT IN ?", sourceID, after, entity.ScanChange_SCAN_CHANGE_REMOVED, unpublishedFindings).
				Order("path").Limit(batchSize).Find(&items).Error; err != nil {
				return err
			}
			if len(items) == 0 {
				return nil
			}
			for _, item := range items {
				if err := yield(item.Position()); err != nil {
					return err
				}
			}
			after = items[len(items)-1].Path
		}
	}
}

// recordPublished marks the manifest entries of each committed publication batch with the File and
// Signature the Library recorded for them.
func (r *locationStage) recordPublished(ctx context.Context, sourceID int64) func([]*library.FileLocation) error {
	return func(originals []*library.FileLocation) error {
		paths := make([]string, 0, len(originals))
		byPath := make(map[string]*library.FileLocation, len(originals))
		for _, original := range originals {
			paths = append(paths, original.Path)
			byPath[original.Path] = original
		}
		var rows, resigned []*Entry
		if err := r.db.WithContext(ctx).Select("id", "path", "observed_signature").Where("location_id = ? AND path IN ?", sourceID, paths).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			original := byPath[row.Path]
			row.MatchedFileID, row.Published = original.FileID, true
			if !bytes.Equal(row.ObservedSignature, original.Signature) {
				row.ObservedSignature, resigned = original.Signature, append(resigned, row)
			}
		}
		return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := resource.UpdateRows(tx, resigned, "id", "observed_signature"); err != nil {
				return err
			}
			return resource.UpdateRows(tx, rows, "id", "matched_file_id", "published")
		})
	}
}
