package scan

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
)

// unpublishedFindings are the per-file read failures of original files. Publication skips such a
// file and keeps its existing Library record, so a later successful Scan observes it again.
var unpublishedFindings = []entity.ScanFinding{entity.ScanFinding_SCAN_FINDING_MISSING, entity.ScanFinding_SCAN_FINDING_UNREADABLE}

func (s *locationStage) publish(ctx context.Context, scope *Scope) error {
	// Resolve continuity before publishing the completed observed ranges.
	if err := s.matchRelocations(ctx); err != nil {
		return err
	}

	// Partial ranges still publish their observed and absent originals in the same transaction.
	_, err := s.exe.Lib().PublishAnalyzed(ctx, s.source.ID, s.manifest(s.source.ID), s.absent(s.source.ID))
	if err != nil {
		return err
	}
	return s.recordPublished(ctx, s.source.ID)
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
			// A File relocated to a path this Scan could not read keeps its old original.
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.MatchedDetail.GetPrior().GetFileId())
			}
			var unread []int64
			if err := r.db.WithContext(ctx).Model(&Entry{}).Where("location_id = ? AND matched_file_id IN ? AND matched_finding IN ?", sourceID, ids, unpublishedFindings).
				Pluck("matched_file_id", &unread).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if slices.Contains(unread, row.MatchedDetail.GetPrior().GetFileId()) {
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
		// Page the observed Job manifest while the independent Library transaction publishes it.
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

func (r *locationStage) recordPublished(ctx context.Context, sourceID int64) error {
	// Resolve only this manifest's published paths from the committed Library in bounded batches.
	var after string
	for {
		var rows []*Entry
		if err := r.db.WithContext(ctx).Where("location_id = ? AND path > ? AND matched_change != ? AND matched_finding NOT IN ?", sourceID, after, entity.ScanChange_SCAN_CHANGE_REMOVED, unpublishedFindings).
			Order("path").Limit(batchSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		paths := make([]string, 0, len(rows))
		for _, row := range rows {
			paths = append(paths, row.Path)
		}
		originals, err := r.exe.Lib().ReadFileOriginalsAt(ctx, sourceID, paths)
		if err != nil {
			return err
		}
		for _, row := range rows {
			old := originals[row.Path]
			if old == nil {
				return fmt.Errorf("published original is missing: Location %d path %q", sourceID, row.Path)
			}
			row.MatchedFileID, row.ObservedSignature = old.FileID, old.Signature
			row.Published = true
		}
		if err := r.saveEntries(ctx, rows); err != nil {
			return err
		}
		after = rows[len(rows)-1].Path
	}
}
