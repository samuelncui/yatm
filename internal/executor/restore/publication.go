package restore

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"gorm.io/gorm/clause"
)

func (a *jobRestoreRunner) beginOutput(ctx context.Context, copy *copyCandidate) error {
	// Record the created output and its source before the engine writes bytes, including attempts whose
	// completion checkpoint fails; a recorded source makes this path the item's own.
	value := &File{ItemID: copy.ItemID, Path: copy.TargetPath, OutputStage: entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_PENDING,
		OutputReadMediaID: copy.MediaID}
	return a.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "item_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"path", "output_read_media_id"}),
	}).Create(value).Error
}

// stageOutput records complete bytes, not a verified Media operation or an original association.
func (a *jobRestoreRunner) stageOutput(ctx context.Context, copy *copyCandidate, signature []byte, size int64, damaged bool) error {
	value := &File{ItemID: copy.ItemID, Path: copy.TargetPath, OutputStage: entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY,
		OutputReadMediaID: copy.MediaID, ResultDamaged: damaged,
		ResultDetail: &entity.RestoreResultDetail{ActualSignature: signature, ActualSize: size}}
	return a.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "item_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"output_stage", "output_read_media_id", "result_detail", "result_damaged"}),
	}).Create(value).Error
}

func (a *jobRestoreRunner) finalizeOutputs(ctx context.Context, mediaID int64) error {
	// Only successful physical finalization authorizes these complete outputs for Library publication.
	if err := a.db.WithContext(ctx).Model(&File{}).
		Where("output_stage = ? AND output_read_media_id = ?", entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, mediaID).
		Update("output_stage", entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED).Error; err != nil {
		return err
	}

	// The attempt reports what could not be published after every other output has its result.
	refused, failure, err := a.publishReadyOutputs(ctx, mediaID)
	if refused > 1 {
		failure = fmt.Errorf("%d restored files were not published, first %w", refused, failure)
	}
	return errors.Join(failure, err)
}

// publishLostOutputs gives the outputs their results that earlier operations staged from a Media that has been
// lost or deleted since. Nobody can load it to finalize it, and its outputs hold the verified bytes. The first
// error is of single files, which stay staged; the second one ends the attempt.
func (a *jobRestoreRunner) publishLostOutputs(ctx context.Context) (failed, err error) {
	var ids []int64
	if err := a.db.WithContext(ctx).Model(&File{}).Where("output_stage >= ? AND result_completed = ? AND output_read_media_id > 0",
		entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, false).Distinct("output_read_media_id").Pluck("output_read_media_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("query the Media of staged Restore outputs failed, %w", err)
	}
	planner := a.newRebuildPlanner()
	for _, id := range ids {
		media, err := planner.mediaByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if media != nil {
			lost, err := planner.isLost(ctx, media)
			if err != nil {
				return nil, err
			}
			if !lost {
				continue
			}
		}
		if err := a.checkStaged(ctx, id); err != nil {
			return nil, err
		}
		a.tracker = executor.NewTracker()
		failed = errors.Join(failed, a.finalizeOutputs(ctx, id))
	}
	return failed, nil
}

// publishReadyOutputs gives the finalized outputs of a Media their results. It returns how many could not be
// published, which leaves the others alone, with the failure of the first one; err ended it early.
func (a *jobRestoreRunner) publishReadyOutputs(ctx context.Context, mediaID int64) (refused int, failure, err error) {
	// Each page looks up the pending copies of its own files alone; listing them all for every page would
	// read the whole Job again.
	pending := a.db.Model(&Copy{}).Select("1").Where("copies.item_id = files.item_id AND copies.status = ?", entity.CopyStatus_COPY_STATUS_PENDING)
	var after int64
	for {
		var outputs []File
		if err := a.db.WithContext(ctx).Where("output_stage = ? AND result_completed = ? AND output_read_media_id = ? AND item_id > ? AND EXISTS (?)",
			entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED, false, mediaID, after, pending).
			Order("item_id").Limit(publicationPage).Find(&outputs).Error; err != nil {
			return refused, failure, err
		}
		if len(outputs) == 0 {
			return refused, failure, nil
		}

		// A rebuilt output names no Media; any candidate of its rebuild describes it. The first of a file is
		// picked here, because SQLite would read all copies of the Media to return them in ID order.
		ids := make([]int64, len(outputs))
		for index := range outputs {
			ids[index] = outputs[index].ItemID
		}
		source := a.db.WithContext(ctx).Where("item_id IN ? AND rebuild = ?", ids, mediaID == scratchMediaID)
		if mediaID != scratchMediaID {
			source = source.Where("media_id = ?", mediaID)
		}
		var copies []Copy
		if err := source.Find(&copies).Error; err != nil {
			return refused, failure, err
		}
		first := make(map[int64]*Copy, len(outputs))
		for index := range copies {
			copy := &copies[index]
			if known := first[copy.ItemID]; known == nil || copy.ID < known.ID {
				first[copy.ItemID] = copy
			}
		}

		page := make([]*finishedOutput, len(outputs))
		for index := range outputs {
			output := &outputs[index]
			copy := first[output.ItemID]
			if copy == nil {
				return refused, failure, fmt.Errorf("Restore output has no copy, item_id=%d", output.ItemID)
			}
			page[index] = &finishedOutput{copy: newCopyCandidate(copy, output), signature: output.ResultDetail.GetActualSignature(),
				size: output.ResultDetail.GetActualSize(), damaged: output.ResultDamaged}
		}
		failures, err := a.completeOutputs(ctx, page)
		if refused == 0 && len(failures) > 0 {
			failure = failures[0]
		}
		refused += len(failures)
		if err != nil {
			return refused, failure, err
		}
		after = ids[len(ids)-1]
	}
}

// publicationPage is how many outputs get their results together. It spreads two commits over that many
// files, and is also the most that a stop between the two leaves published without a result.
const publicationPage = 64
