package scan

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// targetName names the Location whose paths a Scan reads, or the Media it read, otherwise its device,
// from its own bundle.
func targetName(ctx context.Context, exe *executor.Executor, bundle *gorm.DB) string {
	var config Config
	if err := bundle.WithContext(ctx).Select("id", "spec", "media").First(&config, 1).Error; err != nil || config.Spec == nil {
		return ""
	}
	if media := config.Media; media != nil {
		if stored, err := exe.Lib().GetMedia(ctx, media.MediaId); media.MediaId > 0 && err == nil {
			return stored.Name
		}
		if media.Name != "" {
			return media.Name
		}
		return media.Identity
	}
	if device := deviceName(config.Spec); device != "" {
		return device
	}
	// Only explicit roots of one Location give a Scan a single primary target.
	var locationID int64
	for _, selection := range config.Spec.GetSelections() {
		local := selection.GetLocation()
		if local == nil || (locationID != 0 && locationID != local.LocationId) {
			return ""
		}
		locationID = local.LocationId
	}
	if locationID <= 0 {
		return ""
	}
	if location, err := exe.Lib().GetLocation(ctx, locationID); err == nil {
		return location.Name
	}
	return ""
}

func init() {
	// Every Scan, a Media Scan included, publishes or applies its result in its own attempt.
	executor.RegisterJobType(entity.JobKind_JOB_KIND_SCAN, executor.JobFacts{
		ManifestTable: "entries", ConfigRequired: true,
		TargetName: targetName,
	}, newRunner, registerService)
}

type runner struct {
	scopes    []*Scope
	locations []int64
	sources   map[int64]*library.Location
	// recorded looks up the originals of each source while its observations are saved.
	recorded     map[int64]*library.OriginalPaths
	lock         sync.Mutex
	phase        entity.JobPhase
	phaseStarted time.Time
	contentScope *Scope
	// content is the attempt whose durable snapshot and counters the content phases report; it is
	// published before those phases become observable and replaced for the next source scope.
	content *contentStream
	// listing is the running listing that reads the content of a recorded Media; nil otherwise.
	listing       *contentListing
	previewTiming previewTiming
	// counts are the manifest counters the work path maintains; countsKnown is false until an
	// attempt or the first request counted them.
	counts      manifestCounts
	countsKnown bool
	// results are the result counters the work path maintains; resultsKnown is false until an
	// attempt or the first request counted them.
	results      resultCounts
	resultsKnown bool
	exe          *executor.Executor
	job          *executor.Job
	db           *gorm.DB
	// tracker resolves each observed filesystem's identity once for this terminal attempt.
	tracker  *executor.Tracker
	progress *executor.Progress
	// previewOutcomes is the current attempt's Preview classification; it survives the phase
	// that produced it so the Job reports it after the phase ends.
	previewOutcomes previewOutcomes
	// previewContent is the content this attempt already generated, so identical files share one
	// decode and one bundle instead of one per entry.
	previewContent map[string]*previewGeneration
	inflightBytes  atomic.Int64
	logFile        *executor.JobLogWriter
	logger         *logrus.Logger
}

func prepareSchema(db *gorm.DB) error {
	return db.AutoMigrate(&Config{}, &Entry{})
}

func newRunner(ctx context.Context, exe *executor.Executor, job *executor.Job) (executor.Runner, error) {
	// Open all bundle resources before exposing the runner.
	files, err := exe.OpenRunnerFiles(ctx, job.ID)
	if err != nil {
		return nil, err
	}

	// A new runner has no live stage of its own; an attached attempt observes one. A Media Scan that
	// applied what its early-stopped read found reports its result as its failed attempt left it.
	phase := entity.JobPhase_JOB_PHASE_INDEXING
	switch {
	case job.Status == entity.JobStatus_JOB_STATUS_COMPLETED:
		phase = entity.JobPhase_JOB_PHASE_COMPLETED
	case job.CheckpointState() == entity.JobStatus_JOB_STATUS_COMPLETED:
		phase = entity.JobPhase_JOB_PHASE_UNSPECIFIED
	}
	return &runner{
		tracker: executor.NewTracker(),
		phase:   phase, exe: exe, job: job, db: files.DB, progress: executor.NewProgress(), logFile: files.Log, logger: files.Logger,
	}, nil
}

func (r *runner) Index(ctx context.Context) (returnErr error) {
	// Initial creation may transfer a Location reservation; this is the Scan's only preparation.
	r.resetAttemptProgress()
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	defer func() {
		if returnErr != nil {
			r.setPhase(entity.JobPhase_JOB_PHASE_UNSPECIFIED)
		}
	}()
	var config Config
	if err := r.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return err
	}
	// Result counters are counted before this attempt's first write; its work path advances them.
	if err := r.recountResults(ctx); err != nil {
		return err
	}
	// Freeze every selected input before any Location starts content processing or publication.
	if err := r.prepareInputs(ctx, &config); err != nil {
		return err
	}
	// Stop on the first failed Location; earlier Library publications remain committed.
	for _, id := range r.locations {
		if err := r.runScope(ctx, &config, &Scope{LocationID: id}); err != nil {
			return err
		}
	}

	// Metadata commits, and a Media Scan's applied result, remain authoritative if the separate Job
	// checkpoint fails, and a cancellation that arrives after them no longer stops the Scan.
	if err := r.exe.UpdateJobStatus(context.WithoutCancel(ctx), r.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return err
	}
	r.setPhase(entity.JobPhase_JOB_PHASE_COMPLETED)
	return nil
}

// mediaWait reports waiting for a shared Media resource while the session is prepared.
func (r *runner) mediaWait(waiting bool) {
	if waiting {
		r.setPhase(entity.JobPhase_JOB_PHASE_QUEUED)
		return
	}
	r.setPhase(entity.JobPhase_JOB_PHASE_PREPARING_MEDIA)
}

func (r *runner) setPhase(phase entity.JobPhase) {
	// Close the previous phase's timing before exposing the next stage.
	r.lock.Lock()
	previous, started := r.phase, r.phaseStarted
	r.lock.Unlock()
	if previous == phase && !started.IsZero() {
		return
	}
	// A phase that reports manifest counters counts them once, before it becomes observable; its
	// own work path advances them from there. A failed count leaves them to the next request.
	var counts manifestCounts
	var err error
	if countedPhase(phase) {
		counts, err = r.countManifest(context.Background())
	}
	r.lock.Lock()
	if countedPhase(phase) {
		r.counts, r.countsKnown = counts, err == nil
	}
	r.phase = phase
	r.phaseStarted = time.Now()
	r.lock.Unlock()
	if !started.IsZero() {
		r.logResult("Scan phase finished", started, nil, logrus.Fields{"phase": previous.String()})
	}
	r.logInfo("Scan phase started", logrus.Fields{"phase": phase.String()})

	// Publish only phase transitions, keeping runtime samples out of catalog revisions.
	r.exe.TouchJob(r.job.ID)
}
func (r *runner) Phase() entity.JobPhase { r.lock.Lock(); defer r.lock.Unlock(); return r.phase }
func (r *runner) Logger() *logrus.Logger { return r.logger }

func (r *runner) SetActive(active bool) error {
	return executor.SetRunnerFilesActive(r.db, r.logFile, active)
}
func (r *runner) getProgress() *executor.Progress {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.progress
}
func (r *runner) resetAttemptProgress() {
	// Attempts cannot reuse timing or throughput from the previous execution.
	r.lock.Lock()
	r.progress = executor.NewProgress()
	r.phaseStarted = time.Time{}
	r.contentScope = nil
	r.previewTiming = previewTiming{}
	r.previewOutcomes = previewOutcomes{}
	r.previewContent = nil
	r.lock.Unlock()
	r.inflightBytes.Store(0)
}
func (r *runner) Close() error {
	return executor.CloseRunnerFiles(r.db, r.logFile)
}
