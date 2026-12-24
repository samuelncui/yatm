package executortest

import (
	"context"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

// WaitForMediaLease waits until the attempt of the Job waits for its Media lease. An admitted attempt
// reports QUEUED before its runner's first transition as well, so the Job's phase alone does not show
// the wait: the runner's own phase does, and the Job's phase follows it.
func WaitForMediaLease(t testing.TB, exe *executor.Executor, jobID int64, timeout time.Duration) {
	t.Helper()
	ctx := context.Background()
	runner, err := exe.GetJobRunner(ctx, jobID)
	require.NoError(t, err)

	// Read the runner first: a Job snapshot read before the wait began may still be the admission's.
	require.Eventually(t, func() bool {
		if runner.Phase() != entity.JobPhase_JOB_PHASE_QUEUED {
			return false
		}
		job, err := exe.GetJob(ctx, jobID)
		return err == nil && job.Phase == entity.JobPhase_JOB_PHASE_QUEUED
	}, timeout, time.Millisecond)
}
