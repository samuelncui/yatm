package restore

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

// restoreOperation copies from Media; indexing completes the Job when output preparation leaves
// nothing pending.
var restoreOperation = executor.MediaOperationParams{
	Name: "restore", CopyPhase: entity.JobPhase_JOB_PHASE_COPYING_FROM_MEDIA, IndexingCompletes: true,
}

func (a *jobRestoreRunner) Phase() entity.JobPhase {
	return a.state.Phase()
}
