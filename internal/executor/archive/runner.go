package archive

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func init() {
	executor.RegisterJobType(entity.JobKind_JOB_KIND_ARCHIVE,
		executor.JobFacts{ReadyOperations: true, ManifestTable: "items"}, newRunner, registerService)
}

// archiveOperation copies to Media; indexing never completes the Job because preparation fails when
// no item remains.
var archiveOperation = executor.MediaOperationParams{Name: "archive", CopyPhase: entity.JobPhase_JOB_PHASE_COPYING_TO_MEDIA}

type jobArchiveRunner struct {
	lock  sync.Mutex
	state executor.MediaOperationMachine
	exe   *executor.Executor
	job   *executor.Job
	db    *gorm.DB

	progress executor.MediaOperationProgress
	// stageKey is the attempt identity of the sampling window this Media attempt opened.
	stageKey string
	logFile  *executor.JobLogWriter
	logger   *logrus.Logger
}

func newRunner(ctx context.Context, exe *executor.Executor, job *executor.Job) (executor.Runner, error) {
	files, err := exe.OpenRunnerFiles(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	// Build the typed runner from the schema created with this Job bundle.
	runner := &jobArchiveRunner{exe: exe, job: job, db: files.DB, logFile: files.Log, logger: files.Logger}
	runner.state = executor.NewMediaOperationMachine(archiveOperation, &runner.lock, job.CheckpointState(),
		func() { exe.TouchJob(job.ID) }, files.Logger)
	runner.progress = executor.NewMediaOperationProgress(&runner.lock, runner.progressTotals)

	// Discard any uncommitted per-file observations from a prior process.
	if err := runner.resetStagedItems(ctx); err != nil {
		_ = executor.CloseRunnerFiles(files.DB, files.Log)
		return nil, fmt.Errorf("reset archive staged items failed, %w", err)
	}
	return runner, nil
}

func (a *jobArchiveRunner) Index(ctx context.Context) (returnErr error) {
	// Enter the type-specific indexing attempt before touching the manifest.
	if err := a.state.Transition(executor.MediaOperationIndexing); err != nil {
		return err
	}
	defer func() {
		if returnErr == nil {
			return
		}
		if err := a.state.Transition(executor.MediaOperationUnspecified); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()

	// Rebuild the manifest from the durable specification.
	config := new(Config)
	if err := a.db.WithContext(ctx).First(config, 1).Error; err != nil {
		return fmt.Errorf("read archive job config failed, %w", err)
	}
	if err := a.applySpec(ctx, config.Spec); err != nil {
		return err
	}

	// Publish the durable checkpoint before exposing the Media-ready phase.
	if err := a.exe.UpdateJobStatus(ctx, a.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_READY); err != nil {
		return err
	}
	return a.state.Transition(executor.MediaOperationWaitingForMedia)
}

func (a *jobArchiveRunner) writeMedia(ctx context.Context, param *entity.WriteArchiveMediaRequest) error {
	// Enter the Archive Media flow.
	if err := a.state.Transition(executor.MediaOperationPreparingMedia); err != nil {
		return err
	}

	// The runner owns the copy flow while the Backend owns physical Media preparation and finalization.
	archiveErr := a.archiveMedia(ctx, param.Target)

	// Return to the stable phase represented by the committed Job record.
	status, err := executor.ReadJobStatus(context.WithoutCancel(ctx), a.db)
	if err != nil {
		return errors.Join(archiveErr, fmt.Errorf("read archive job state failed, %w", err),
			a.state.Transition(executor.MediaOperationWaitingForMedia))
	}
	if status == entity.JobStatus_JOB_STATUS_COMPLETED {
		a.createCompanionPreview(context.WithoutCancel(ctx))
		return errors.Join(archiveErr, a.state.Transition(executor.MediaOperationCompleted))
	}
	return errors.Join(archiveErr, a.state.Transition(executor.MediaOperationWaitingForMedia))
}

func (a *jobArchiveRunner) Phase() entity.JobPhase {
	return a.state.Phase()
}

func (a *jobArchiveRunner) Close() error {
	return executor.CloseRunnerFiles(a.db, a.logFile)
}

func (a *jobArchiveRunner) Logger() *logrus.Logger {
	return a.logger
}

func (a *jobArchiveRunner) SetActive(active bool) error {
	return executor.SetRunnerFilesActive(a.db, a.logFile, active)
}
