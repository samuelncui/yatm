package restore

import (
	"context"
	"errors"

	"github.com/samuelncui/yatm/internal/executor"
	"gorm.io/gorm"
)

// freezeFileSelections chooses the version of each logical File that reconnects it, the one archived last,
// before any output is published. Every version is written as reconnecting, so only a File selected with
// several versions has rows to change.
func freezeFileSelections(tx *gorm.DB) error {
	var repeated []int64
	if err := tx.Model(&File{}).Group("file_id").Having("COUNT(*) > 1").Pluck("file_id", &repeated).Error; err != nil {
		return err
	}
	for _, id := range repeated {
		var versions []File
		if err := tx.Where("file_id = ?", id).Order("last_archived_at_ns DESC, item_id DESC").Find(&versions).Error; err != nil {
			return err
		}
		for _, older := range versions[1:] {
			older.Selected.Reconnect = false
			if err := tx.Model(&File{}).Where("item_id = ?", older.ItemID).Update("selected", older.Selected).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *jobRestoreRunner) prepareOutputs(ctx context.Context) error {
	a.tracker = executor.NewTracker()
	// Assign each unclaimed version a logical output path; the filesystem decides other collisions
	// when the output is created. A claimed path belongs to its item and is never chosen again.
	var after int64
	names := &outputNames{numbers: make(map[string]int)}
	for {
		var files []File
		if err := a.db.WithContext(ctx).Where("item_id > ? AND result_completed = ? AND output_read_media_id = 0", after, false).
			Order("item_id").Limit(batchSize).Find(&files).Error; err != nil {
			return err
		}
		if len(files) == 0 {
			return nil
		}
		outputs, err := a.exe.OpenRestoreOutputs(ctx, a.destination)
		if err != nil {
			return err
		}
		desired := make([]string, 0, len(files))
		for _, file := range files {
			desired = append(desired, file.Selected.GetDesiredPath())
		}
		if names.original, err = a.readOriginals(ctx, desired); err != nil {
			return err
		}
		for _, file := range files {
			after = file.ItemID
			target, err := a.chooseOutput(ctx, file.ItemID, file.Selected.GetDesiredPath(), names, nil)
			if err != nil {
				return err
			}
			if target != file.Path {
				if err := a.db.WithContext(ctx).Model(&File{}).Where("item_id = ?", file.ItemID).Update("path", target).Error; err != nil {
					return err
				}
			}

			// Adopt equal existing content only after reading it; other content is left in place, and
			// an item-local inspection failure is reported by the Media attempt.
			matched, _, err := a.outputMatches(ctx, outputs, target, file.Selected.GetSignature(), file.Size)
			var local *restoreItemError
			if errors.As(err, &local) || (err == nil && !matched) {
				continue
			}
			if err != nil {
				return err
			}
			var copy Copy
			if err := a.db.WithContext(ctx).Where("item_id = ?", file.ItemID).First(&copy).Error; err != nil {
				return err
			}
			file.Path = target
			candidate := newCopyCandidate(&copy, &file)
			// Content that cannot be published now stays pending with the reason, for a Media operation.
			if _, err := a.completeOutputs(ctx, []*finishedOutput{{copy: candidate, signature: candidate.Signature, size: candidate.Size}}); err != nil {
				return err
			}
		}
	}
}
