package restore

import (
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// TestRestoreMediaOperationParams pins what Restore's state machine differs by: indexing may
// complete the Job, and copying reports COPYING_FROM_MEDIA.
func TestRestoreMediaOperationParams(t *testing.T) {
	machine := executor.NewMediaOperationMachine(restoreOperation, new(sync.Mutex), entity.JobStatus_JOB_STATUS_PREPARING, func() {}, logrus.New())
	require.NoError(t, machine.Transition(executor.MediaOperationIndexing))
	require.NoError(t, machine.Transition(executor.MediaOperationCompleted))

	machine = executor.NewMediaOperationMachine(restoreOperation, new(sync.Mutex), entity.JobStatus_JOB_STATUS_READY, func() {}, logrus.New())
	require.NoError(t, machine.Transition(executor.MediaOperationPreparingMedia))
	require.NoError(t, machine.Transition(executor.MediaOperationCopying))
	require.Equal(t, entity.JobPhase_JOB_PHASE_COPYING_FROM_MEDIA, machine.Phase())
	require.EqualError(t, machine.Transition(executor.MediaOperationIndexing), "invalid restore state transition, from=5 to=1")
}
