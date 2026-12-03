package restore

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

// progressTotals counts the selected versions and the completed ones. Each File row is one selected
// version, whatever number of Media copies it has.
func (a *jobRestoreRunner) progressTotals() (total, copied executor.Counts) {
	if err := a.db.Model(&File{}).Select("count(*)", "coalesce(sum(size), 0)").
		Row().Scan(&total.Files, &total.Bytes); err != nil {
		a.logger.WithError(err).Error("query restore total progress failed")
	}
	if err := a.db.Model(&File{}).Select("count(*)", "coalesce(sum(size), 0)").Where("result_completed = ?", true).
		Row().Scan(&copied.Files, &copied.Bytes); err != nil {
		a.logger.WithError(err).Error("query restore copied progress failed")
	}
	return total, copied
}

func (a *jobRestoreRunner) progressSnapshot() *entity.Progress {
	// Counter initialization and phase observation share the runner state lock.
	a.lock.Lock()
	defer a.lock.Unlock()
	return a.progress.ReportLocked(a.state.PhaseLocked(), a.stageKey)
}
