package executor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/ignore"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/preview"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

var (
	ErrJobBusy       = usertext.With(errors.New("job is running"), "This Job is in progress. Cancel the Job, or wait until it ends.")
	ErrJobNotRunning = errors.New("job is not running")
)

// attemptCancelledByOperator is the reason a cancelled attempt records. The operator acts on Jobs,
// so the internal context error is not what a reader of the Job should see.
const attemptCancelledByOperator = "Cancelled by the operator"

// attemptInterrupted is the reason of an attempt that ended with the process that ran it.
const attemptInterrupted = "The service stopped before this Job ended. Create the Job again."

// errCancelledByOperator is the cancellation cause Cancel attaches, so an attempt that returns the
// context error is still reported as the operator's action rather than as an unnamed cancellation.
var errCancelledByOperator = errors.New(attemptCancelledByOperator)

type jobExecutionSettingsKey struct{}

// WithJobExecutionSettings freezes validated pipeline limits into an attempt context.
func WithJobExecutionSettings(ctx context.Context, settings *entity.JobExecutionSettings) context.Context {
	return context.WithValue(
		ctx, jobExecutionSettingsKey{}, proto.Clone(settings).(*entity.JobExecutionSettings),
	)
}

// JobExecutionSettings returns the pipeline limits frozen at this attempt's admission boundary.
func JobExecutionSettings(ctx context.Context) (*entity.JobExecutionSettings, error) {
	settings, ok := ctx.Value(jobExecutionSettingsKey{}).(*entity.JobExecutionSettings)
	if !ok {
		return nil, fmt.Errorf("Job execution Settings are not configured")
	}
	return proto.Clone(settings).(*entity.JobExecutionSettings), nil
}

// TransferOptions maps the attempt's Job execution settings onto the transfer engine's read buffer,
// result queue, result batch and result flush interval. The engine owns the queue and the delivery
// cadence, so a runner's result writer only persists the batches the engine hands over. read_batch
// is not an engine option: it is the manifest page size each runner's own pager reads. The content of
// native files is read in turns of their disks, which every Job of the Executor shares. buffers is the
// run's part of the operation's memory.
func (e *Executor) TransferOptions(settings *entity.JobExecutionSettings, buffers Buffers) []transfer.Option {
	return []transfer.Option{
		transfer.WithReadBuffer(int(settings.GetReadBufferMax())),
		transfer.WithResultBuffer(int(settings.GetWriteBufferMax())),
		transfer.WithResultBatch(int(settings.GetWriteBatchSize())),
		transfer.WithResultFlushInterval(time.Duration(settings.GetFlushIntervalMs()) * time.Millisecond),
		transfer.WithBufferMemory(buffers.Transfer),
		transfer.WithDiskSchedule(transfer.DiskSchedule{
			Scheduler: e.diskTurns, TurnBytes: buffers.Turn,
		}),
	}
}

func (e *Executor) withJobExecutionSettings(ctx context.Context) (context.Context, error) {
	if e.settings == nil {
		return nil, fmt.Errorf("Settings module is not configured")
	}
	settings, err := e.settings.Job.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Job execution Settings failed, %w", err)
	}
	return WithJobExecutionSettings(ctx, settings.GetExecution()), nil
}

type attempt struct {
	cancel context.CancelCauseFunc
	// leases are the device leases the attempt holds; the attempt's end releases them.
	leases    *devicepkg.Leases
	startedAt time.Time
	phase     entity.JobPhase
}

type jobMutex struct {
	lock sync.Mutex
	refs int
}

// Previewer is the Preview behavior consumed by Job runners and public APIs.
type Previewer interface {
	CheckGeneration(context.Context) error
	Capabilities(context.Context) (*entity.GetPreviewCapabilitiesResponse, error)
	Supports(sourcePath string, settings *entity.PreviewJobSettings) bool
	// Exists answers whether one content already has published assets, which is what decides
	// reuse. It reads no manifest: a bundle is renamed into place, so it is complete or absent.
	Exists(signature []byte) (bool, error)
	Generate(ctx context.Context, sourcePath string, sha256 []byte, size, mtimeNS int64, force bool, settings *entity.PreviewJobSettings) ([]byte, error)
	Manifest(signature []byte) (*entity.PreviewManifest, error)
	Open(signature []byte, role string) (*preview.OpenedAsset, error)
}

type Executor struct {
	db       *gorm.DB
	reader   *gorm.DB
	lib      *library.Library
	settings *settingspkg.Module

	tapes            *devicepkg.Tapes
	discs            *devicepkg.Discs
	queue            *devicepkg.Queue
	preparedReadLock sync.Mutex
	disks            *devicepkg.HardDisks
	// diskTurns gives the file I/O of every Job turns on each disk.
	diskTurns *transfer.Scheduler
	// series owns the writes to Media series and the background computation of their parity shards.
	series *seriesManager

	runnersLock sync.Mutex
	runners     map[int64]Runner

	jobLocksLock sync.Mutex
	jobLocks     map[int64]*jobMutex

	attemptsLock sync.Mutex
	attempts     map[int64]*attempt
	quiescing    bool

	jobRevisionLock sync.Mutex
	jobRevision     int64

	paths    Paths
	access   []compiledAccessRange
	previews Previewer
	// Protected by preparedReadLock; one last prepared observation per configured device, never live I/O state.
	preparedRead map[string]*entity.TapePreparedRead
}

type Paths struct {
	Work   string        `yaml:"work"`
	Access []AccessRange `yaml:"access"`
	Source string        `yaml:"source,omitempty"`
	Target string        `yaml:"target,omitempty"`
	// DataShardScratch and ParityShardScratch are the scratch directories of Media series, which may be
	// one directory; empty is not configured.
	DataShardScratch   string `yaml:"data_shard_scratch,omitempty"`
	ParityShardScratch string `yaml:"parity_shard_scratch,omitempty"`
}

type AccessRange struct {
	Root   string `yaml:"root"`
	Ignore string `yaml:"ignore"`
}

// compiledAccessRange is one administrator boundary with its rules compiled once.
type compiledAccessRange struct {
	root    string
	matcher *ignore.Matcher
}

type Scripts struct {
	// Tapes are the Tape scripts, which the device layer runs.
	Tapes devicepkg.TapeScripts

	// Discs are the Disc scripts, which the device layer runs.
	Discs devicepkg.DiscScripts

	// HardDisks are the Volume's Info script and Script groups, which the device layer runs.
	HardDisks devicepkg.HardDiskScripts
}

// UseDiskProvider replaces the provider of the Hard disks a Volume can live on, which defaults to the
// machine's own. Tests and the Demo use it to offer made-up disks. Call it before the Executor serves.
func (e *Executor) UseDiskProvider(provider disk.Provider) { e.disks.UseProvider(provider) }

// UseTapes serves the configured Tape drives again with scripts and, when given, provider, which
// defaults to the machine's own. Tests and benchmarks use it to drive a stand-in drive. A handle
// opened before keeps the scripts it was opened with; call it while no Job holds a Tape drive.
func (e *Executor) UseTapes(scripts devicepkg.TapeScripts, provider devicepkg.TapeProvider) {
	var devices []string
	for _, listed := range e.tapes.List(context.Background()) {
		devices = append(devices, listed.Device)
	}
	e.tapes = devicepkg.NewTapes(e.queue, devices, scripts, e.paths.Work)
	if provider != nil {
		e.tapes.UseProvider(provider)
	}
}

func New(
	db *gorm.DB, lib *library.Library, appSettings *settingspkg.Module,
	devices []string, paths Paths, scripts Scripts, previews Previewer,
) *Executor {
	value := &Executor{
		db:       db,
		lib:      lib,
		settings: appSettings,
		queue:    devicepkg.NewQueue(),
		runners:  make(map[int64]Runner),
		jobLocks: make(map[int64]*jobMutex),
		attempts: make(map[int64]*attempt),
		paths:    paths,
		previews: previews,

		diskTurns: transfer.NewScheduler(transfer.NewGrouper()),
	}
	value.series = newSeriesManager(tools.ShutdownContext, value)

	value.tapes = devicepkg.NewTapes(value.queue, devices, scripts.Tapes, paths.Work)
	value.discs = devicepkg.NewDiscs(value.queue, nil, scripts.Discs, paths.Work)
	value.disks = devicepkg.NewHardDisks(value.queue, scripts.HardDisks, paths.Work)

	// Administrator rules are immutable after construction; compile them once.
	for _, access := range value.AccessRanges() {
		value.access = append(value.access, compiledAccessRange{root: access.Root, matcher: ignore.Compile(access.Ignore)})
	}
	return value
}

// NewWithCatalog routes Catalog reads independently of the sole SQLite writer.
func NewWithCatalog(write, read *gorm.DB, lib *library.Library, appSettings *settingspkg.Module,
	devices, discDevices []string, paths Paths, scripts Scripts, previews Previewer,
) *Executor {
	value := New(write, lib, appSettings, devices, paths, scripts, previews)
	value.discs = devicepkg.NewDiscs(value.queue, discDevices, scripts.Discs, paths.Work)
	value.reader = read
	return value
}

func (e *Executor) readDB() *gorm.DB {
	if e.reader != nil {
		return e.reader
	}
	return e.db
}

func (e *Executor) AutoMigrate() error {
	// Format validation precedes schema or query-projection changes.
	if err := dataformat.InitializeCatalog(e.db); err != nil {
		return err
	}
	if err := dataformat.CheckBundles(e.db, e.paths.Work); err != nil {
		return err
	}
	if err := e.db.AutoMigrate(ModelJob); err != nil {
		return err
	}

	// Continue the published revision sequence; migration already assigns initial revisions.
	var revision int64
	if err := e.db.Unscoped().Model(&jobRow{}).Select("COALESCE(MAX(revision), 0)").Scan(&revision).Error; err != nil {
		return fmt.Errorf("read current Job revision failed, %w", err)
	}
	e.jobRevision = revision
	return nil
}

// CreateJob persists a complete typed Job Bundle before starting asynchronous indexing.
func (e *Executor) CreateJob(
	ctx context.Context,
	kind entity.JobKind,
	priority int64,
	initialize func(*gorm.DB) error,
) (*Job, error) {
	return e.createJob(ctx, kind, priority, initialize)
}

func (e *Executor) createJob(ctx context.Context, kind entity.JobKind, priority int64, initialize func(*gorm.DB) error) (_ *Job, rerr error) {
	if priority < 0 {
		return nil, usertext.With(fmt.Errorf("%w: Job priority must not be negative, value=%d", ErrInvalidRequest, priority), "The priority must not be negative. Use 0 or a larger number.")
	}
	// Validate the type before creating any durable data.
	if _, err := getRunnerFactory(kind); err != nil {
		return nil, err
	}

	// Allocate the catalog ID before creating the bundle that uses it as its path.
	row := &jobRow{ExecutorID: localExecutorID, Kind: kind}
	if err := e.db.WithContext(ctx).Create(row).Error; err != nil {
		return nil, fmt.Errorf("create job catalog failed, %w", err)
	}
	job := row.snapshot()
	unlockJob := e.lockJob(job.ID)
	defer unlockJob()
	defer func() {
		if rerr == nil {
			return
		}
		rerr = errors.Join(rerr, e.cleanupFailedJob(ctx, job.ID))
	}()

	// Create the common Job DB before the kind-specific manifest.
	if err := e.createBundle(ctx, job, &JobRecord{
		ID:         singletonJobID,
		Status:     entity.JobStatus_JOB_STATUS_PREPARING,
		Checkpoint: entity.JobStatus_JOB_STATUS_PREPARING,
		Priority:   priority,
	}, initialize); err != nil {
		return nil, err
	}

	// Create the kind-specific schema before returning the RPC response.
	runner, err := e.GetJobRunner(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	created, err := e.GetJob(ctx, job.ID)
	if err != nil {
		return nil, err
	}
	if err := e.startAttempt(job.ID, runner, false, entity.JobStatus_JOB_STATUS_FAILED, runner.Index); err != nil {
		return nil, err
	}
	created.Phase = entity.JobPhase_JOB_PHASE_INDEXING
	e.TouchJob(job.ID)
	return created, nil
}

// startAttempt freezes the attempt's settings, registers it and runs it asynchronously. Only an
// attempt that reaches a Device admits the Device settings; failureState is where a failure leaves the Job.
func (e *Executor) startAttempt(
	jobID int64, runner Runner, admitDevices bool, failureState entity.JobStatus,
	run func(context.Context) error,
) error {
	// Freeze operator tunables and register the attempt once so duplicate starts fail deterministically.
	runCtx, cancel := context.WithCancelCause(tools.ShutdownContext)
	runCtx, err := e.withJobExecutionSettings(runCtx)
	if err == nil && admitDevices {
		runCtx, err = e.withDeviceSettings(runCtx)
	}
	if err != nil {
		cancel(context.Canceled)
		return fmt.Errorf("start job failed, id=%d, %w", jobID, err)
	}
	if err := e.beginAttempt(jobID, cancel); err != nil {
		cancel(context.Canceled)
		return fmt.Errorf("start job failed, id=%d, %w", jobID, err)
	}
	if err := e.startAttemptTiming(runCtx, jobID); err != nil {
		cancel(context.Canceled)
		e.endAttempt(jobID)
		runner.Logger().WithError(err).Errorf("start Job attempt timing failed, id=%d", jobID)
		return err
	}

	// Run asynchronously while keeping shutdown and cancellation observable.
	tools.Working()
	go func() {
		defer tools.Done()
		defer e.endAttempt(jobID)
		defer e.finishAttemptTiming(jobID, runner)
		defer cancel(context.Canceled)
		err := run(runCtx)
		// Log the failure before publishing the failure state, so a reader that sees the state also finds its cause.
		if err != nil {
			runner.Logger().WithContext(runCtx).WithError(err).Errorf("job attempt failed, id=%d", jobID)
		}
		e.recordAttemptResult(runCtx, jobID, runner, err, failureState)
	}()
	return nil
}

// UpdateJobStatus records that a runner reached the durable checkpoint `to`, which is also the
// Job's state. `from` guards against a duplicate or concurrent transition. The checkpoint retains
// the manifest position for result inspection; it does not authorize restarting a failed Job.
func (e *Executor) UpdateJobStatus(
	ctx context.Context, jobID int64, from, to entity.JobStatus,
) error {
	return e.advanceJob(ctx, jobID, from, map[string]any{"checkpoint": to, "status": to})
}

// UpdateJobCheckpoint records that a runner reached the durable checkpoint `to` while leaving the
// Job's state to the attempt's result: a Media Scan whose read stopped early applies what it read
// and still fails.
func (e *Executor) UpdateJobCheckpoint(
	ctx context.Context, jobID int64, from, to entity.JobStatus,
) error {
	return e.advanceJob(ctx, jobID, from, map[string]any{"checkpoint": to})
}

// advanceJob writes updates to the Job record when its checkpoint is still `from`.
func (e *Executor) advanceJob(ctx context.Context, jobID int64, from entity.JobStatus, updates map[string]any) error {
	db, closeDB, err := e.openStateDB(jobID)
	if err != nil {
		return err
	}
	defer closeDB()

	// A runner advances the manifest checkpoint and durable state; its active attempt supplies the live phase.
	result := db.WithContext(ctx).Model(&JobRecord{}).
		Where("id = ? AND checkpoint = ?", singletonJobID, from).
		Updates(updates)
	if result.Error != nil {
		return fmt.Errorf("update Job status failed, id=%d, %w", jobID, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("update Job status failed, id=%d status=%s", jobID, from)
	}
	e.TouchJob(jobID)
	return nil
}

func (e *Executor) GetJobRunner(ctx context.Context, id int64) (Runner, error) {
	e.runnersLock.Lock()
	runner := e.runners[id]
	e.runnersLock.Unlock()
	if runner != nil {
		return runner, nil
	}

	// Build the type-specific Job object without holding the cache lock.
	job, err := e.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	factory, err := getRunnerFactory(job.Kind)
	if err != nil {
		return nil, err
	}
	runner, err = factory(ctx, e, job)
	if err != nil {
		return nil, fmt.Errorf("create job runner failed, id=%d kind=%s, %w", id, job.Kind, err)
	}
	if err := runner.SetActive(false); err != nil {
		return nil, errors.Join(err, runner.Close())
	}

	// Publish exactly one cached object even if a caller bypasses the Job lock.
	e.runnersLock.Lock()
	if existing := e.runners[id]; existing != nil {
		e.runnersLock.Unlock()
		_ = runner.Close()
		return existing, nil
	}
	e.runners[id] = runner
	e.runnersLock.Unlock()
	return runner, nil
}

// StartJob starts one asynchronous typed attempt through the common lifecycle.
func (e *Executor) StartJob(
	ctx context.Context,
	jobID int64,
	kind entity.JobKind,
	run func(context.Context, Runner) error,
) error {
	// Serialize admission against typed reads and Job deletion.
	unlockJob := e.lockJob(jobID)
	defer unlockJob()

	// Reject terminal work before allocating an attempt.
	job, err := e.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Status != entity.JobStatus_JOB_STATUS_READY {
		return usertext.With(fmt.Errorf("job cannot start from status %s", job.Status), "This Job cannot start now. Refresh the Job list and check its status.")
	}
	if job.Kind != kind {
		return usertext.With(fmt.Errorf("unexpected job kind, id=%d got=%s want=%s", jobID, job.Kind, kind), "The command does not apply to this kind of Job. Check the Job ID.")
	}
	runner, err := e.GetJobRunner(ctx, jobID)
	if err != nil {
		return err
	}
	// Archive and Restore return to Media selection when an operation started from READY fails.
	failureState := entity.JobStatus_JOB_STATUS_FAILED
	if facts, _ := jobFactsOf(kind); facts.ReadyOperations {
		failureState = entity.JobStatus_JOB_STATUS_READY
	}
	return e.startAttempt(jobID, runner, true, failureState, func(ctx context.Context) error { return run(ctx, runner) })
}

func (e *Executor) Cancel(jobID int64) error {
	e.attemptsLock.Lock()
	attempt := e.attempts[jobID]
	e.attemptsLock.Unlock()

	if attempt == nil {
		return usertext.With(fmt.Errorf("cancel job failed, id=%d, %w", jobID, ErrJobNotRunning), "This Job has no operation in progress. Refresh the Job list.")
	}
	// The cause is what the Job records as its reason, so the operator's action is named rather
	// than left as the internal context error the runner returns.
	attempt.cancel(errCancelledByOperator)
	return nil
}

// UseJobRunner executes a typed read while excluding concurrent Job deletion.
func (e *Executor) UseJobRunner(
	ctx context.Context,
	jobID int64,
	kind entity.JobKind,
	use func(Runner) error,
) error {
	unlockJob := e.lockJob(jobID)
	defer unlockJob()

	// Resolve only the expected typed runner while deletion remains excluded.
	job, err := e.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	if job.Kind != kind {
		return usertext.With(fmt.Errorf("unexpected job kind, id=%d got=%s want=%s", jobID, job.Kind, kind), "The command does not apply to this kind of Job. Check the Job ID.")
	}
	runner, err := e.GetJobRunner(ctx, jobID)
	if err != nil {
		return fmt.Errorf("get job runner failed, id=%d, %w", jobID, err)
	}
	if err := use(runner); err != nil {
		return fmt.Errorf("use job runner failed, id=%d, %w", jobID, err)
	}
	return nil
}

// StartJob starts one asynchronous attempt with the Job's runner of the type its kind registers.
func StartJob[R Runner](ctx context.Context, e *Executor, jobID int64, kind entity.JobKind, run func(context.Context, R) error) error {
	return e.StartJob(ctx, jobID, kind, func(ctx context.Context, value Runner) error {
		runner, err := typedRunner[R](kind, value)
		if err != nil {
			return err
		}
		return run(ctx, runner)
	})
}

// UseJobRunner executes a read with the Job's runner of the type its kind registers.
func UseJobRunner[R Runner](ctx context.Context, e *Executor, jobID int64, kind entity.JobKind, use func(R) error) error {
	return e.UseJobRunner(ctx, jobID, kind, func(value Runner) error {
		runner, err := typedRunner[R](kind, value)
		if err != nil {
			return err
		}
		return use(runner)
	})
}

func typedRunner[R Runner](kind entity.JobKind, value Runner) (R, error) {
	runner, ok := value.(R)
	if !ok {
		return runner, fmt.Errorf("unexpected job runner, kind=%s type=%T", kind, value)
	}
	return runner, nil
}

func (e *Executor) lockJob(jobID int64) func() {
	e.jobLocksLock.Lock()
	mutex := e.jobLocks[jobID]
	if mutex == nil {
		mutex = new(jobMutex)
		e.jobLocks[jobID] = mutex
	}
	mutex.refs++
	e.jobLocksLock.Unlock()

	mutex.lock.Lock()
	return func() {
		mutex.lock.Unlock()
		e.jobLocksLock.Lock()
		mutex.refs--
		if mutex.refs == 0 {
			delete(e.jobLocks, jobID)
		}
		e.jobLocksLock.Unlock()
	}
}

func (e *Executor) IsRunning(jobID int64) bool {
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()
	return e.attempts[jobID] != nil
}

// RunningJobIDs returns a stable snapshot of active Job attempts.
func (e *Executor) RunningJobIDs() []int64 {
	e.attemptsLock.Lock()
	ids := e.runningJobIDsLocked()
	e.attemptsLock.Unlock()

	return ids
}

// TryQuiesce rejects new attempts after confirming that current operations have drained.
func (e *Executor) TryQuiesce() ([]int64, bool) {
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()

	ids := e.runningJobIDsLocked()
	if len(ids) > 0 {
		return ids, false
	}
	e.quiescing = true
	return nil, true
}

func (e *Executor) runningJobIDsLocked() []int64 {
	ids := make([]int64, 0, len(e.attempts))
	for id := range e.attempts {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (e *Executor) beginAttempt(jobID int64, cancel context.CancelCauseFunc) error {
	// Reserve admission before the first runner transition or durable timing write.
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()
	if e.quiescing || e.attempts[jobID] != nil {
		return ErrJobBusy
	}

	// Keep runner files active for the admitted attempt's complete lifetime.
	e.runnersLock.Lock()
	runner := e.runners[jobID]
	e.runnersLock.Unlock()
	// A deletion between runner lookup and admission leaves no cached runner to activate.
	if runner != nil {
		if err := runner.SetActive(true); err != nil {
			return fmt.Errorf("activate Job resources failed, id=%d, %w", jobID, err)
		}
	}
	e.attempts[jobID] = &attempt{cancel: cancel, leases: e.queue.NewLeases(), phase: entity.JobPhase_JOB_PHASE_QUEUED}
	return nil
}

func (e *Executor) endAttempt(jobID int64) {
	// Keep the last working phase visible until resources and publication have settled.
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()
	current := e.attempts[jobID]
	if current == nil {
		return
	}
	e.runnersLock.Lock()
	runner := e.runners[jobID]
	e.runnersLock.Unlock()
	if runner != nil {
		if err := runner.SetActive(false); err != nil {
			logrus.WithError(err).Errorf("release idle Job resources failed, id=%d", jobID)
		}
	}

	// Release every lease and Media series the attempt still holds; retained leases stay unavailable.
	current.leases.Release()
	e.series.release(jobID)

	// Readers and new starts observe settlement only after its final catalog revision exists.
	if !current.startedAt.IsZero() {
		if err := e.publishJobProjection(context.Background(), jobID); err != nil {
			logrus.WithError(err).Errorf("touch Job catalog failed, id=%d", jobID)
		}
	}
	delete(e.attempts, jobID)
}

func (e *Executor) withNextJobRevision(update func(int64) (bool, error)) error {
	e.jobRevisionLock.Lock()
	defer e.jobRevisionLock.Unlock()

	revision := e.jobRevision + 1
	changed, err := update(revision)
	if err != nil {
		return err
	}
	// Never expose a polling cursor that has no persisted catalog observation.
	if changed {
		e.jobRevision = revision
	}
	return nil
}

func (e *Executor) currentJobRevision() int64 {
	e.jobRevisionLock.Lock()
	defer e.jobRevisionLock.Unlock()
	return e.jobRevision
}

// TouchJob publishes a runtime phase change through the catalog revision.
func (e *Executor) TouchJob(jobID int64) {
	// Runner terminal phases do not end the attempt's result, timing and resource settlement.
	e.runnersLock.Lock()
	runner := e.runners[jobID]
	e.runnersLock.Unlock()
	if runner != nil {
		e.attemptsLock.Lock()
		if current := e.attempts[jobID]; current != nil {
			phase := runner.Phase()
			if phase != entity.JobPhase_JOB_PHASE_UNSPECIFIED && phase != entity.JobPhase_JOB_PHASE_COMPLETED {
				current.phase = phase
			}
		}
		e.attemptsLock.Unlock()
	}

	// Reconcile the query projection from the authoritative bundle on every publication.
	err := e.publishJobProjection(context.Background(), jobID)
	if err != nil {
		logrus.WithError(err).Errorf("touch Job catalog failed, id=%d", jobID)
	}
}

func (e *Executor) removeRunner(jobID int64) Runner {
	e.runnersLock.Lock()
	defer e.runnersLock.Unlock()

	runner := e.runners[jobID]
	delete(e.runners, jobID)
	return runner
}

// Settings returns the Settings module the Executor was constructed with.
func (e *Executor) Settings() *settingspkg.Module { return e.settings }

func (e *Executor) Lib() *library.Library {
	return e.lib
}

func (e *Executor) Paths() Paths {
	return e.paths
}

// Queue is the device lease queue Media sessions share, so a test can hold a device a Job then waits for.
func (e *Executor) Queue() *devicepkg.Queue {
	return e.queue
}

func (e *Executor) Previews() Previewer {
	return e.previews
}
