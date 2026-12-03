package restore

import (
	"context"
	"fmt"
	"path"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (a *jobRestoreRunner) completeOutput(ctx context.Context, copy *copyCandidate, actualSignature []byte, size int64, damaged bool) error {
	// The same verified final file supplies restore metadata and the new original observation.
	full, err := a.exe.RestoreOutputPath(ctx, a.destination, copy.TargetPath)
	if err != nil {
		return err
	}
	if !damaged && copy.FileVersionID != 0 {
		if err := a.restoreMetadata(copy.TargetPath, copy.Mode, copy.MtimeNS); err != nil {
			return err
		}
	}
	info, err := executor.Lstat(full)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("Restore output is not an ordinary file: %q", copy.TargetPath)
	}
	facts, err := executor.InspectLocationFacts(info)
	if err != nil {
		return err
	}
	result := &library.RestoreResult{SourceFileID: copy.FileID, SourceVersionID: copy.FileVersionID, LocationID: a.destination.GetLocationId(),
		Path:      path.Join(a.destination.GetPath(), copy.TargetPath),
		Signature: copy.Signature, ExpectedSize: copy.Size, ActualSignature: actualSignature, ActualSize: size}
	if damaged {
		result.Outcome = library.RestoreDamaged
	}
	if a.destination.GetLocationId() == 0 {
		return a.checkpointResult(ctx, copy, result)
	}

	// Ignore suppresses indexing, not recovery; ignored and damaged bytes remain restore-only outputs.
	location, err := a.exe.Lib().GetLocation(ctx, a.destination.LocationId)
	if err != nil {
		return err
	}
	var selected File
	if err := a.db.WithContext(ctx).First(&selected, copy.ItemID).Error; err != nil {
		return err
	}
	publication := &library.RestorePublication{Result: *result, Reconnect: selected.Selected.GetReconnect(),
		ParentID: selected.Selected.GetParentId(), Name: selected.Selected.GetName(),
		Version: &library.FileVersion{ID: copy.FileVersionID, FileID: copy.FileID, Signature: copy.Signature,
			Size: copy.Size, Mode: copy.Mode, MtimeNS: copy.MtimeNS, LastArchivedAtNS: selected.LastArchivedAtNS},
		Original: &library.FileLocation{Size: size, Mode: facts.Mode, MtimeNS: facts.MtimeNs, Signature: actualSignature}}
	if !damaged && !location.Ignored(result.Path, false) {
		publication.Tracking = a.tracker.Observe(full, info)
	}
	result, err = a.exe.Lib().PublishRestore(ctx, publication)
	if err != nil {
		return err
	}
	return a.checkpointResult(ctx, copy, result)
}

func (a *jobRestoreRunner) checkpointResult(ctx context.Context, copy *copyCandidate, result *library.RestoreResult) error {
	// Keep per-item output facts and all equivalent Media candidates in one Job checkpoint.
	var summary restoreSummary
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Every candidate of an item shares its state, so completing its pending candidates also
		// tells the summary what the item reported before this checkpoint.
		summary = restoreSummary{}
		updated := tx.Model(&Copy{}).Where("item_id = ? AND status = ?", copy.ItemID, entity.CopyStatus_COPY_STATUS_PENDING).
			Update("status", entity.CopyStatus_COPY_STATUS_COMPLETED)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 0 {
			summary.add(true, nil, -1)
		} else {
			// A repeated checkpoint replaces the earlier outcome of an already completed item.
			var completed []int64
			if err := tx.Model(&Copy{}).Where("item_id = ?", copy.ItemID).Limit(1).Pluck("id", &completed).Error; err != nil {
				return err
			}
			if len(completed) == 0 {
				return fmt.Errorf("Restore item is missing, item_id=%d", copy.ItemID)
			}
			var previous []File
			if err := tx.Where("item_id = ?", copy.ItemID).Limit(1).Find(&previous).Error; err != nil {
				return err
			}
			var old *File
			if len(previous) != 0 {
				old = &previous[0]
			}
			summary.add(false, old, -1)
		}

		message := "Restored"
		switch result.Outcome {
		case library.RestoreReconnected:
			message = "Original reconnected"
		case library.RestoreNewFile:
			message = "Restored as a new File"
		case library.RestoreIgnored:
			message = "Restored without linking: ignored path"
		case library.RestoreDamaged:
			message = "Damaged output retained; not linked"
		}
		output := &File{ItemID: copy.ItemID, Path: copy.TargetPath, ResultCompleted: true, ResultLinked: result.ResultFileID != 0,
			ResultDamaged: result.Outcome == library.RestoreDamaged,
			ResultDetail: &entity.RestoreResultDetail{ActualSignature: result.ActualSignature, ActualSize: result.ActualSize,
				Message: message, ResultFileId: result.ResultFileID}}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "item_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"result_completed", "result_linked", "result_damaged", "result_detail"}),
		}).Create(output).Error; err != nil {
			return err
		}
		summary.add(false, output, 1)

		// Indexing owns its final checkpoint; only the existence of an unsatisfied item matters.
		var pending []int64
		if err := tx.Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).
			Limit(1).Pluck("id", &pending).Error; err != nil {
			return err
		}
		if len(pending) != 0 {
			return nil
		}

		// Completion moves the manifest position with the state: both describe the same Job.
		return executor.UpdateJobStatus(tx, entity.JobStatus_JOB_STATUS_READY, entity.JobStatus_JOB_STATUS_COMPLETED)
	}); err != nil {
		return err
	}
	a.advanceSummary(summary)
	return nil
}
