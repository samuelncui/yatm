package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

func (e *Executor) startAttemptTiming(ctx context.Context, jobID int64) error {
	// Read the complete Job record created with the bundle.
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		return err
	}
	defer closeDB()
	// Callers admit only newly created preparation or a READY Media operation.
	// A new Media operation replaces the previous operation's timing and error without changing state.
	startedAt := time.Now()
	if err := db.WithContext(ctx).Model(&JobRecord{}).Where("id = ?", singletonJobID).Updates(map[string]any{
		"latest_attempt_started_at_ns":  startedAt.UnixNano(),
		"latest_attempt_finished_at_ns": nil,
		"error":                         "",
	}).Error; err != nil {
		return fmt.Errorf("record Job attempt start failed, id=%d, %w", jobID, err)
	}

	// Keep the monotonic clock component for live and final elapsed calculations.
	e.attemptsLock.Lock()
	e.attempts[jobID].startedAt = startedAt
	e.attemptsLock.Unlock()
	return nil
}

func (e *Executor) finishAttemptTiming(jobID int64, runner Runner) {
	// Convert monotonic elapsed time into the durable end boundary despite wall-clock changes.
	e.attemptsLock.Lock()
	startedAt := e.attempts[jobID].startedAt
	e.attemptsLock.Unlock()
	finishedAt := startedAt.Add(time.Since(startedAt)).UnixNano()

	// Runner cancellation must not prevent recording the completed attempt.
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		runner.Logger().WithError(err).Errorf("finish Job attempt timing failed, id=%d", jobID)
		return
	}
	defer closeDB()
	if err := db.Model(&JobRecord{}).Where("id = ?", singletonJobID).
		Update("latest_attempt_finished_at_ns", finishedAt).Error; err != nil {
		runner.Logger().WithError(err).Errorf("finish Job attempt timing failed, id=%d", jobID)
	}
}

// ApplyAttemptProgress adds elapsed time for the latest attempt without counting time waiting for work.
// Callers hold the Job read lock so a new attempt cannot replace the observed timing.
func (e *Executor) ApplyAttemptProgress(ctx context.Context, jobID int64, progress *entity.Progress) error {
	// Active phase and timing come from the attempt, independently of progress polling.
	progress.ElapsedMs = nil
	e.attemptsLock.Lock()
	current := e.attempts[jobID]
	if current != nil {
		// A live runner phase is newer than the attempt's copy, which TouchJob updates only after
		// the transition, and the stage was computed for it. The attempt owns the phase only while
		// the runner reports none: admission before its first transition, and settlement after it.
		if stage := progress.Stage; stage != nil && (stage.Phase == entity.JobPhase_JOB_PHASE_UNSPECIFIED || stage.Phase == entity.JobPhase_JOB_PHASE_COMPLETED) {
			stage.Phase = current.phase
		}
		if !current.startedAt.IsZero() {
			progress.ElapsedMs = proto.Int64(time.Since(current.startedAt).Milliseconds())
		}
		e.attemptsLock.Unlock()
		return nil
	}
	e.attemptsLock.Unlock()

	// An abruptly interrupted attempt has no known final duration.
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		return err
	}
	defer closeDB()
	var record JobRecord
	if err := db.WithContext(ctx).First(&record, singletonJobID).Error; err != nil {
		return fmt.Errorf("read Job attempt timing failed, id=%d, %w", jobID, err)
	}

	// Cached runner phases describe retained work; only an active attempt exposes a live phase.
	if progress.Stage != nil {
		progress.Stage = &entity.StageProgress{Phase: entity.JobPhase_JOB_PHASE_UNSPECIFIED,
			Unit: progress.Stage.Unit, Completed: progress.Stage.Completed,
			EstimateState: entity.EstimateState_ESTIMATE_STATE_NOT_APPLICABLE}
	}
	var catalog jobRow
	if err := e.readDB().WithContext(ctx).Select("id", "kind").First(&catalog, jobID).Error; err != nil {
		return fmt.Errorf("read Job kind failed, id=%d, %w", jobID, err)
	}
	// A manifest is complete at READY or COMPLETED. A COMPLETED checkpoint keeps it complete after
	// the attempt failed, as for a Media Scan that applied what its early-stopped read found.
	checkpoint := record.Checkpoint
	facts, _ := jobFactsOf(catalog.Kind)
	switch {
	case facts.ReadyOperations:
		progress.TotalKnown = checkpoint == entity.JobStatus_JOB_STATUS_READY || checkpoint == entity.JobStatus_JOB_STATUS_COMPLETED
	case checkpoint == entity.JobStatus_JOB_STATUS_COMPLETED:
		progress.TotalKnown = true
	}
	if record.LatestAttemptStartedAtNS != nil && record.LatestAttemptFinishedAtNS != nil {
		progress.ElapsedMs = proto.Int64(max(0, (*record.LatestAttemptFinishedAtNS-*record.LatestAttemptStartedAtNS)/int64(time.Millisecond)))
	}
	return nil
}

// recordAttemptResult publishes the ended operation and its reason together. Preparation failures,
// a Scan's read included, are terminal; Archive and Restore Media failures return to their
// pre-operation state.
func (e *Executor) recordAttemptResult(
	ctx context.Context, jobID int64, runner Runner, failure error, failureState entity.JobStatus,
) {
	// Store the result in the existing Job record even after cancellation.
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		runner.Logger().WithError(err).Error("record Job result failed")
		return
	}
	defer closeDB()
	var record JobRecord
	if err := db.First(&record, singletonJobID).Error; err != nil {
		runner.Logger().WithError(err).Error("record Job result failed")
		return
	}
	// Successful publications survive a later Media cleanup error; otherwise use the operation's
	// failure state. No failed Job is promoted back to its retained manifest checkpoint.
	state, message := record.Status, ""
	if failure != nil {
		state, message = failureState, attemptFailureReason(ctx, failure)
		if failureState == entity.JobStatus_JOB_STATUS_READY && record.Status == entity.JobStatus_JOB_STATUS_COMPLETED {
			state = record.Status
		}
	}
	updated := db.Model(&JobRecord{}).Where("id = ?", singletonJobID).
		Updates(map[string]any{"status": state, "error": message})
	if updated.Error != nil {
		runner.Logger().WithError(updated.Error).Error("record Job result failed")
		return
	}
	// Publish the changed state to Job list consumers.
	e.TouchJob(jobID)
}

// attemptFailureReason is the reason a settled attempt records. The runner reports the error the
// interrupted work produced, which for a cancellation is the context error and names no actor; the
// cause on the attempt context names one, so the operator's own action records as
// attemptCancelledByOperator instead of the internal error.
func attemptFailureReason(ctx context.Context, failure error) string {
	if errors.Is(failure, context.Canceled) && errors.Is(context.Cause(ctx), errCancelledByOperator) {
		return attemptCancelledByOperator
	}
	return usertext.Describe(failure)
}
