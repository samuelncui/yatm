package restore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

func init() {
	executor.RegisterJobType(entity.JobKind_JOB_KIND_RESTORE,
		executor.JobFacts{ReadyOperations: true, ManifestTable: "copies", ParityScratch: true}, newRunner, registerService)
}

type jobRestoreRunner struct {
	lock         sync.Mutex
	state        executor.MediaOperationMachine
	exe          *executor.Executor
	job          *executor.Job
	db           *gorm.DB
	destination  *entity.RestoreDestination
	allowDamaged bool

	progress executor.MediaOperationProgress
	// summary is the result summary the work path maintains; summaryKnown is false until an
	// attempt or the first request counted it.
	summary      restoreSummary
	summaryKnown bool
	// stageKey is the attempt identity of the sampling window this Media attempt opened.
	stageKey string
	logFile  *executor.JobLogWriter
	logger   *logrus.Logger
	tracker  *executor.Tracker

	// contributed counts the finished rebuild steps of the running copy.
	contributed atomic.Int64
	// unreadable and undecided keep shards this process could not read out of rebuilds: for good, or as
	// long as others do when the failure does not decide their health. Only planning reads them, and lock
	// guards what a running copy adds. mediaFailures wait for their read session to finalize.
	unreadable, undecided unreadable
	mediaFailures         []*shardFailure
	// replan asks for another planning because a running copy lost a source.
	replan atomic.Bool
}

func newRunner(ctx context.Context, exe *executor.Executor, job *executor.Job) (executor.Runner, error) {
	files, err := exe.OpenRunnerFiles(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	db := files.DB

	// Recover the frozen creation options only after admitting the current candidate schema.
	var config Config
	if err := db.WithContext(ctx).First(&config, 1).Error; err != nil {
		_ = executor.CloseRunnerFiles(db, files.Log)
		return nil, err
	}

	// Build the typed runner from the complete Job schema created with its bundle.
	runner := &jobRestoreRunner{
		exe: exe, job: job, db: db, logFile: files.Log, logger: files.Logger,
		destination: config.Spec.GetDestination(), allowDamaged: config.Spec.GetAllowDamagedCopies(),
		unreadable: make(unreadable), undecided: make(unreadable),
	}
	runner.state = executor.NewMediaOperationMachine(restoreOperation, &runner.lock, job.CheckpointState(),
		func() { exe.TouchJob(job.ID) }, files.Logger)
	runner.progress = executor.NewMediaOperationProgress(&runner.lock, runner.progressTotals)
	if config.LegacyRoot != "" && runner.destination == nil {
		runner.destination = &entity.RestoreDestination{RootPath: config.LegacyRoot, ExecutorId: "local"}
	}
	return runner, nil
}

func (a *jobRestoreRunner) Index(ctx context.Context) (returnErr error) {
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
		return fmt.Errorf("read restore job config failed, %w", err)
	}
	if err := a.applySpec(ctx, config.Spec); err != nil {
		return err
	}

	// Files whose bytes all lie in the scratch directories need no Media choice; one that fails stays
	// pending with its reason.
	failed, err := a.settleRebuilds(ctx, false)
	if err != nil {
		return err
	}
	if failed != nil {
		a.logger.WithContext(ctx).WithError(failed).Warn("Restore without Media left files behind")
	}
	var pending int64
	if err := a.db.WithContext(ctx).Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error; err != nil {
		return err
	}
	if pending == 0 {
		if err := a.exe.UpdateJobStatus(ctx, a.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
			return err
		}
		return a.state.Transition(executor.MediaOperationCompleted)
	}

	// Publish the durable checkpoint before exposing the Media-ready phase.
	if err := a.exe.UpdateJobStatus(ctx, a.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_READY); err != nil {
		return err
	}
	return a.state.Transition(executor.MediaOperationWaitingForMedia)
}

func (a *jobRestoreRunner) restore(ctx context.Context, param *entity.RestoreMediaRequest) error {
	// Enter the Restore Media flow.
	if err := a.state.Transition(executor.MediaOperationPreparingMedia); err != nil {
		return err
	}

	// The runner owns the copy flow while the Backend owns physical Media preparation and finalization.
	var err error
	if param.WithoutMedia {
		err = a.restoreWithoutMedia(ctx)
	} else {
		err = a.restoreMedia(ctx, param.Target)
	}
	if err == nil {
		a.progress.Drop()
	}

	// Return to the stable phase represented by the committed Job record.
	next := executor.MediaOperationWaitingForMedia
	status, readErr := executor.ReadJobStatus(context.WithoutCancel(ctx), a.db)
	if readErr != nil {
		err = errors.Join(err, fmt.Errorf("read restore job state failed, %w", readErr))
	} else if status == entity.JobStatus_JOB_STATUS_COMPLETED {
		next = executor.MediaOperationCompleted
	}
	return errors.Join(err, a.state.Transition(next))
}

// restoreWithoutMedia tries again what the end of a Media operation does with files that need no Media,
// for those it left pending.
func (a *jobRestoreRunner) restoreWithoutMedia(ctx context.Context) error {
	if err := a.recountSummary(ctx); err != nil {
		return err
	}
	if _, err := a.exe.RestoreOutputPath(ctx, a.destination, ""); err != nil {
		return err
	}
	if err := a.checkStaged(ctx, scratchMediaID); err != nil {
		return err
	}
	unpublished, err := a.publishLostOutputs(ctx)
	if err != nil {
		return err
	}
	failed, err := a.settleRebuilds(ctx, true)
	return errors.Join(unpublished, failed, err)
}

func (a *jobRestoreRunner) Close() error {
	return executor.CloseRunnerFiles(a.db, a.logFile)
}

func (a *jobRestoreRunner) Logger() *logrus.Logger {
	return a.logger
}

func (a *jobRestoreRunner) SetActive(active bool) error {
	return executor.SetRunnerFilesActive(a.db, a.logFile, active)
}
