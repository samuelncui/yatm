package restore

import (
	"context"

	"github.com/samuelncui/yatm/entity"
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
	return a.publishReadyOutputs(ctx, mediaID)
}

func (a *jobRestoreRunner) publishReadyOutputs(ctx context.Context, mediaID int64) error {
	var after int64
	for {
		items := a.db.Model(&Copy{}).Select("item_id").Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Group("item_id")
		var outputs []File
		if err := a.db.WithContext(ctx).Where("output_stage = ? AND result_completed = ? AND output_read_media_id = ? AND item_id > ? AND item_id IN (?)",
			entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_FINALIZED, false, mediaID, after, items).
			Order("item_id").Limit(batchSize).Find(&outputs).Error; err != nil {
			return err
		}
		if len(outputs) == 0 {
			return nil
		}
		for _, output := range outputs {
			var copy Copy
			if err := a.db.WithContext(ctx).Where("item_id = ? AND media_id = ?", output.ItemID, output.OutputReadMediaID).First(&copy).Error; err != nil {
				return err
			}
			candidate := newCopyCandidate(&copy, &output)
			if err := a.completeOutput(ctx, candidate, output.ResultDetail.GetActualSignature(), output.ResultDetail.GetActualSize(), output.ResultDamaged); err != nil {
				return err
			}
			after = output.ItemID
		}
	}
}
