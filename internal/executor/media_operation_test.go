package executor

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/samuelncui/yatm/entity"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// TestMediaOperationTransitions pins the complete transition table. Only indexing completing the Job
// depends on the kind; every other pair is the same for Archive and Restore.
func TestMediaOperationTransitions(t *testing.T) {
	allowed := map[[2]MediaOperationState]bool{
		{MediaOperationUnspecified, MediaOperationIndexing}:            true,
		{MediaOperationIndexing, MediaOperationUnspecified}:            true,
		{MediaOperationIndexing, MediaOperationWaitingForMedia}:        true,
		{MediaOperationWaitingForMedia, MediaOperationPreparingMedia}:  true,
		{MediaOperationPreparingMedia, MediaOperationQueued}:           true,
		{MediaOperationQueued, MediaOperationPreparingMedia}:           true,
		{MediaOperationPreparingMedia, MediaOperationCopying}:          true,
		{MediaOperationPreparingMedia, MediaOperationWaitingForMedia}:  true,
		{MediaOperationPreparingMedia, MediaOperationCompleted}:        true,
		{MediaOperationCopying, MediaOperationFinalizingMedia}:         true,
		{MediaOperationCopying, MediaOperationWaitingForMedia}:         true,
		{MediaOperationFinalizingMedia, MediaOperationWaitingForMedia}: true,
		{MediaOperationFinalizingMedia, MediaOperationCompleted}:       true,
		{MediaOperationIndexing, MediaOperationCopying}:                true,
		{MediaOperationFinalizingMedia, MediaOperationCopying}:         true,
		{MediaOperationCopying, MediaOperationCompleted}:               true,
		{MediaOperationCopying, MediaOperationUnspecified}:             true,

		// Only an Archive that writes a Media series enters these.
		{MediaOperationPreparingMedia, MediaOperationWaitingForParity}:  true,
		{MediaOperationWaitingForParity, MediaOperationPreparingMedia}:  true,
		{MediaOperationWaitingForParity, MediaOperationWaitingForMedia}: true,
		{MediaOperationPreparingMedia, MediaOperationComputingParity}:   true,
		{MediaOperationComputingParity, MediaOperationPreparingMedia}:   true,
		{MediaOperationComputingParity, MediaOperationWaitingForMedia}:  true,
		{MediaOperationPreparingMedia, MediaOperationWritingParity}:     true,
		{MediaOperationWritingParity, MediaOperationCopying}:            true,
		{MediaOperationWritingParity, MediaOperationFinalizingMedia}:    true,
		{MediaOperationWritingParity, MediaOperationWaitingForMedia}:    true,
	}
	for _, indexingCompletes := range []bool{false, true} {
		params := MediaOperationParams{Name: "test", IndexingCompletes: indexingCompletes}
		for from := MediaOperationUnspecified; from <= MediaOperationWritingParity; from++ {
			for to := MediaOperationUnspecified; to <= MediaOperationWritingParity; to++ {
				changed := 0
				machine := MediaOperationMachine{params: params, lock: new(sync.Mutex), state: from, changed: func() { changed++ }}
				err := machine.Transition(to)
				want := allowed[[2]MediaOperationState{from, to}] ||
					indexingCompletes && from == MediaOperationIndexing && to == MediaOperationCompleted
				if !want {
					require.EqualError(t, err, fmt.Sprintf("invalid test state transition, from=%d to=%d", from, to))
					require.Equal(t, from, machine.state)
					require.Zero(t, changed, "a rejected transition publishes nothing")
					continue
				}
				require.NoError(t, err, "from=%d to=%d indexing_completes=%t", from, to, indexingCompletes)
				require.Equal(t, to, machine.state)
				require.Equal(t, 1, changed, "an accepted transition publishes the new phase")
			}
		}
	}
}

func TestMediaOperationPhases(t *testing.T) {
	// Each state reports one live phase; copying reports the kind's copy phase.
	for _, copyPhase := range []entity.JobPhase{entity.JobPhase_JOB_PHASE_COPYING_TO_MEDIA, entity.JobPhase_JOB_PHASE_COPYING_FROM_MEDIA} {
		for state, phase := range map[MediaOperationState]entity.JobPhase{
			MediaOperationWaitingForParity: entity.JobPhase_JOB_PHASE_WAITING_FOR_PARITY,
			MediaOperationComputingParity:  entity.JobPhase_JOB_PHASE_COMPUTING_PARITY,
			MediaOperationWritingParity:    entity.JobPhase_JOB_PHASE_WRITING_PARITY,
			MediaOperationUnspecified:      entity.JobPhase_JOB_PHASE_UNSPECIFIED,
			MediaOperationIndexing:         entity.JobPhase_JOB_PHASE_INDEXING,
			MediaOperationWaitingForMedia:  entity.JobPhase_JOB_PHASE_UNSPECIFIED,
			MediaOperationQueued:           entity.JobPhase_JOB_PHASE_QUEUED,
			MediaOperationPreparingMedia:   entity.JobPhase_JOB_PHASE_PREPARING_MEDIA,
			MediaOperationCopying:          copyPhase,
			MediaOperationFinalizingMedia:  entity.JobPhase_JOB_PHASE_FINALIZING_MEDIA,
			MediaOperationCompleted:        entity.JobPhase_JOB_PHASE_COMPLETED,
		} {
			machine := MediaOperationMachine{params: MediaOperationParams{CopyPhase: copyPhase}, lock: new(sync.Mutex), state: state}
			require.Equal(t, phase, machine.Phase(), "state=%d", state)
		}
	}

	// A reopened runner starts from its Job's checkpoint.
	for checkpoint, state := range map[entity.JobStatus]MediaOperationState{
		entity.JobStatus_JOB_STATUS_PREPARING: MediaOperationUnspecified,
		entity.JobStatus_JOB_STATUS_READY:     MediaOperationWaitingForMedia,
		entity.JobStatus_JOB_STATUS_COMPLETED: MediaOperationCompleted,
		entity.JobStatus_JOB_STATUS_FAILED:    MediaOperationUnspecified,
	} {
		require.Equal(t, state, NewMediaOperationMachine(MediaOperationParams{}, new(sync.Mutex), checkpoint, nil, nil).state)
	}
}

func TestMediaOperationMediaWait(t *testing.T) {
	logger, hook := logtest.NewNullLogger()
	changed := 0
	machine := NewMediaOperationMachine(MediaOperationParams{Name: "test", CopyPhase: entity.JobPhase_JOB_PHASE_COPYING_TO_MEDIA},
		new(sync.Mutex), entity.JobStatus_JOB_STATUS_READY, func() { changed++ }, logger)
	require.NoError(t, machine.Transition(MediaOperationPreparingMedia))

	// Waiting for the Media resource reports QUEUED once, and the end of the wait returns to preparation.
	machine.MediaWait(true)
	machine.MediaWait(true)
	require.Equal(t, entity.JobPhase_JOB_PHASE_QUEUED, machine.Phase())
	require.Equal(t, 2, changed)
	machine.MediaWait(false)
	require.Equal(t, entity.JobPhase_JOB_PHASE_PREPARING_MEDIA, machine.Phase())
	require.Equal(t, 3, changed)
	require.Empty(t, hook.AllEntries())

	// A wait report outside Media preparation is logged and leaves the phase unchanged.
	require.NoError(t, machine.Transition(MediaOperationCopying))
	machine.MediaWait(true)
	require.Equal(t, entity.JobPhase_JOB_PHASE_COPYING_TO_MEDIA, machine.Phase())
	require.Len(t, hook.AllEntries(), 1)
	require.Equal(t, "test Media wait phase transition failed", hook.LastEntry().Message)
}

func TestMediaOperationProgressBuildsFromTotals(t *testing.T) {
	var lock sync.Mutex
	calls := 0
	holder := NewMediaOperationProgress(&lock, func() (total, copied Counts) {
		calls++
		return Counts{Files: 4, Bytes: 40}, Counts{Files: 1, Bytes: 10}
	})

	// The counters are built once from the kind's totals and kept until dropped.
	progress := holder.Get()
	require.Same(t, progress, holder.Get())
	require.Equal(t, 1, calls)
	live := progress.ToEntity()
	require.EqualValues(t, 40, live.TotalBytes)
	require.EqualValues(t, 4, live.TotalFileCount)
	require.EqualValues(t, 10, live.CopiedBytes)
	require.EqualValues(t, 1, live.CopiedFileCount)

	// A reply reads those counters for the phase observed under the runner's lock.
	lock.Lock()
	report := holder.ReportLocked(entity.JobPhase_JOB_PHASE_COPYING_FROM_MEDIA, progress.StagePrefix())
	lock.Unlock()
	require.Equal(t, entity.JobPhase_JOB_PHASE_COPYING_FROM_MEDIA, report.GetStage().GetPhase())
	require.EqualValues(t, 40, report.GetStage().GetTotal())
	require.EqualValues(t, 10, report.GetStage().GetCompleted())

	// Dropping rebuilds the counters from the totals on the next use.
	holder.Drop()
	require.NotSame(t, progress, holder.Get())
	require.Equal(t, 2, calls)
}

func TestTypedJobRunnerHelpers(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t)
	job := createTestJob(t, exe, entity.JobKind_JOB_KIND_ARCHIVE, 0)
	waitJobStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_READY)

	// A read receives the runner its kind registers; another kind or runner type is an error before use.
	require.NoError(t, UseJobRunner(ctx, exe, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(r *testRunner) error {
		require.Equal(t, job.ID, r.job.ID)
		return nil
	}))
	unused := func(*testRunner) error { return fmt.Errorf("runner used") }
	require.EqualError(t, UseJobRunner(ctx, exe, job.ID, entity.JobKind_JOB_KIND_SCAN, unused),
		fmt.Sprintf("unexpected job kind, id=%d got=JOB_KIND_ARCHIVE want=JOB_KIND_SCAN", job.ID))
	require.EqualError(t, UseJobRunner(ctx, exe, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(*unavailableRunner) error { return nil }),
		fmt.Sprintf("use job runner failed, id=%d, unexpected job runner, kind=JOB_KIND_ARCHIVE type=*executor.testRunner", job.ID))

	// An attempt runs with the typed runner; a runner of another type fails the attempt with that reason.
	ran := make(chan int64, 1)
	require.NoError(t, StartJob(ctx, exe, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(_ context.Context, r *testRunner) error {
		ran <- r.job.ID
		return nil
	}))
	require.Equal(t, job.ID, <-ran)
	waitJobReleased(t, exe, job.ID)
	require.NoError(t, StartJob(ctx, exe, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(context.Context, *unavailableRunner) error { return nil }))
	failed := waitJobStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_READY)
	require.Contains(t, failed.Error, "unexpected job runner, kind=JOB_KIND_ARCHIVE type=*executor.testRunner")
}
