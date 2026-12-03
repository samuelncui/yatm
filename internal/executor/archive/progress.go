package archive

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

// progressTotals counts the manifest and the items published on Media.
func (a *jobArchiveRunner) progressTotals() (total, copied executor.Counts) {
	if err := a.db.Model(&Item{}).
		Select("count(id)", "coalesce(sum(size), 0)").
		Row().Scan(&total.Files, &total.Bytes); err != nil {
		a.logger.WithError(err).Error("query archive total progress failed")
	}

	// Only published Media copies seed durable completed work after reopening or retry.
	if err := a.db.Model(&Item{}).
		Select("count(id)", "coalesce(sum(size), 0)").
		Where("status = ?", entity.CopyStatus_COPY_STATUS_SUBMITTED).
		Row().Scan(&copied.Files, &copied.Bytes); err != nil {
		a.logger.WithError(err).Error("query archive copied progress failed")
	}
	return total, copied
}

func (a *jobArchiveRunner) progressSnapshot() *entity.Progress {
	// Counter initialization and phase observation share the runner state lock.
	a.lock.Lock()
	defer a.lock.Unlock()
	return a.progress.ReportLocked(a.state.PhaseLocked(), a.stageKey)
}
