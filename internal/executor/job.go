package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/plugin/soft_delete"
)

const (
	localExecutorID    = "local"
	singletonJobID     = 1
	defaultJobPageSize = 20
	maxJobPageSize     = 200
)

// ModelJob is the opaque jobs-catalog model used by schema migration and inspection code.
var ModelJob = &jobRow{}

var ErrJobNotFound = errors.New("job not found")

// ErrInvalidRequest marks a request the caller must correct; every service reports it as invalid input.
var ErrInvalidRequest = errors.New("invalid request")

// jobRow is the Executor catalog's query projection. Authoritative lifecycle state remains in
// JobRecord and is copied into a Job snapshot when the catalog row is read.
type jobRow struct {
	ID         int64          `gorm:"primaryKey;autoIncrement;index:idx_executor_id,priority:2"`
	ExecutorID string         `gorm:"type:varchar(128);not null;index:idx_executor_id,priority:1"`
	Kind       entity.JobKind `gorm:"not null;default:0;index:idx_jobs_kind"`

	CreatedAtNS int64                 `gorm:"not null;autoCreateTime:nano" json:"created_at_ns,string"`
	UpdatedAtNS int64                 `gorm:"not null;autoUpdateTime:nano;index:idx_job_updated_at" json:"updated_at_ns,string"`
	DeletedAtNS soft_delete.DeletedAt `gorm:"type:bigint;softDelete:nano,DeletedAtField:UpdatedAtNS,DeletedAtFieldUnit:nano;index:idx_job_deleted_at" json:"deleted_at_ns,string"`
	// Revision counts catalog changes, for listing what changed since a revision.
	Revision int64 `gorm:"not null;default:0;index:idx_job_revision"`
}

func (jobRow) TableName() string {
	return "jobs"
}

func (row *jobRow) snapshot() *Job {
	return &Job{
		ID:          row.ID,
		Kind:        row.Kind,
		CreatedAtNS: row.CreatedAtNS,
		UpdatedAtNS: row.UpdatedAtNS,
		DeletedAtNS: int64(row.DeletedAtNS),
		Revision:    row.Revision,
	}
}

// Job is one runtime snapshot assembled from the Executor catalog, its durable JobRecord, and the
// attached runner's live phase. It is not a GORM model.
type Job struct {
	ID          int64
	CreatedAtNS int64 `json:"created_at_ns,string"`
	UpdatedAtNS int64 `json:"updated_at_ns,string"`
	DeletedAtNS int64 `json:"deleted_at_ns,string"`
	Revision    int64

	// TargetName names what the Job is about, derived from its own parameters when it is read.
	TargetName string
	Error      string
	Kind       entity.JobKind
	Status     entity.JobStatus
	Priority   int64
	Phase      entity.JobPhase
	// Checkpoint retains the last published manifest position for runner reconstruction and result
	// inspection. Admission uses Status; a complete manifest does not make a FAILED Job executable.
	Checkpoint entity.JobStatus
}

// CheckpointState reports the last published manifest position for retained result inspection.
func (job *Job) CheckpointState() entity.JobStatus {
	return job.Checkpoint
}

type JobRecord struct {
	ID       int64            `gorm:"primaryKey;autoIncrement:false;check:id = 1"`
	Status   entity.JobStatus `gorm:"not null"`
	Priority int64            `gorm:"not null"`
	Error    string
	// Checkpoint retains the manifest position across a failed or stopped attempt.
	Checkpoint entity.JobStatus

	LatestAttemptStartedAtNS  *int64 `json:"latest_attempt_started_at_ns,string,omitempty"`
	LatestAttemptFinishedAtNS *int64 `json:"latest_attempt_finished_at_ns,string,omitempty"`
}

type JobPage struct {
	Jobs     []*Job
	Revision int64
	HasMore  bool
}

// ToEntity converts the internal catalog projection to its public Job representation.
func (job *Job) ToEntity() *entity.Job {
	value := &entity.Job{
		Id:          job.ID,
		Kind:        job.Kind,
		Status:      job.Status,
		Priority:    job.Priority,
		CreatedAtNs: job.CreatedAtNS,
		UpdatedAtNs: job.UpdatedAtNS,
		DeletedAtNs: job.DeletedAtNS,
		Phase:       job.Phase,
		Error:       job.Error,
		Revision:    job.Revision,
	}
	if job.TargetName != "" {
		value.TargetName = proto.String(job.TargetName)
	}
	return value
}

func (JobRecord) TableName() string {
	return "job"
}

// DeleteJobs removes the selected Job bundles. A dry run validates the same selection and
// reports how many Jobs it would delete without removing a bundle or a catalog row.
func (e *Executor) DeleteJobs(ctx context.Context, dryRun bool, ids ...int64) (int64, error) {
	var deleted int64
	for _, id := range uniqueIDs(ids) {
		if _, err := e.validateDeletable(ctx, id); err != nil {
			return 0, err
		}
		if !dryRun {
			if err := e.deleteJob(ctx, id); err != nil {
				return 0, err
			}
		}
		deleted++
	}
	return deleted, nil
}

// validateDeletable reports the running or missing conditions deletion rejects, or returns the Job.
func (e *Executor) validateDeletable(ctx context.Context, id int64) (*Job, error) {
	if e.IsRunning(id) {
		return nil, fmt.Errorf("delete running job failed, id=%d, %w", id, ErrJobBusy)
	}
	return e.GetJob(ctx, id)
}

func (e *Executor) deleteJob(ctx context.Context, id int64) error {
	unlockJob := e.lockJob(id)
	defer unlockJob()

	job, err := e.validateDeletable(ctx, id)
	if err != nil {
		return err
	}

	// Retain cached resources until their owner confirms cleanup succeeded.
	e.runnersLock.Lock()
	runner := e.runners[id]
	e.runnersLock.Unlock()
	if runner != nil {
		if err := runner.Close(); err != nil {
			return fmt.Errorf("close job runner failed, id=%d, %w", id, err)
		}
		e.removeRunner(id)
	}
	if facts, _ := jobFactsOf(job.Kind); facts.ParityScratch {
		if err := e.RemoveRestoreScratch(id); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(e.jobWorkPath(id)); err != nil {
		return fmt.Errorf("remove job bundle failed, id=%d, %w", id, err)
	}

	// Publish the tombstone and its polling revision in one statement. Server shutdown does not cancel
	// it: a row left live without its bundle would fail the bundle check of the next start.
	if err := e.withNextJobRevision(func(revision int64) (bool, error) {
		now := e.db.NowFunc().UnixNano()
		updated := e.db.WithContext(context.WithoutCancel(ctx)).Model(&jobRow{}).Where("id = ?", id).
			Updates(map[string]any{"revision": revision, "deleted_at_ns": now, "updated_at_ns": now})
		if updated.Error != nil {
			return false, updated.Error
		}
		if updated.RowsAffected != 1 {
			return false, ErrJobNotFound
		}
		return true, nil
	}); err != nil {
		return fmt.Errorf("delete job catalog failed, id=%d, %w", id, err)
	}
	return nil
}

func (e *Executor) MGetJob(ctx context.Context, ids ...int64) (map[int64]*Job, error) {
	ids = uniqueIDs(ids)
	if len(ids) == 0 {
		return map[int64]*Job{}, nil
	}

	// Load catalog rows in one query, then hydrate each local Job DB.
	rows := make([]*jobRow, 0, len(ids))
	if err := e.readDB().WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query job catalog failed, %w", err)
	}
	result := make(map[int64]*Job, len(rows))
	for _, row := range rows {
		job := row.snapshot()
		if err := e.hydrateJob(ctx, job); err != nil {
			return nil, err
		}
		result[job.ID] = job
	}
	for _, id := range ids {
		if result[id] == nil {
			return nil, usertext.With(fmt.Errorf("get job failed, id=%d, %w", id, ErrJobNotFound), "Job %d does not exist. Refresh the Job list.", id)
		}
	}
	return result, nil
}

func (e *Executor) GetJob(ctx context.Context, id int64) (*Job, error) {
	jobs, err := e.MGetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	return jobs[id], nil
}

func (e *Executor) ListJob(ctx context.Context, filter *entity.JobFilter) (*JobPage, error) {
	// Select either incremental polling or one snapshot page.
	if filter == nil {
		filter = &entity.JobFilter{}
	}
	if filter.Kind != nil {
		if _, valid := entity.JobKind_name[int32(*filter.Kind)]; !valid || *filter.Kind == entity.JobKind_JOB_KIND_UNSPECIFIED {
			return nil, fmt.Errorf("%w: invalid Job kind filter", ErrInvalidRequest)
		}
	}
	if filter.ChangedAfterRevision != nil {
		return e.listChangedJobs(ctx, filter)
	}

	// Freeze initial pagination at one valid catalog revision.
	snapshot := e.currentJobRevision()
	if filter.SnapshotRevision != nil {
		snapshot = *filter.SnapshotRevision
		if snapshot < 0 || snapshot > e.currentJobRevision() {
			return nil, fmt.Errorf("%w: Job listing snapshot revision is invalid, revision=%d", ErrInvalidRequest, snapshot)
		}
	}
	limit, err := jobPageSize(filter.Limit)
	if err != nil {
		return nil, err
	}

	// Read only one catalog page before hydrating the matching Job DBs.
	query := e.readDB().WithContext(ctx).Where("revision > 0 AND revision <= ?", snapshot).Order("id DESC")
	query = filterJobKind(query, filter)
	if filter.BeforeId != nil {
		if *filter.BeforeId <= 0 {
			return nil, fmt.Errorf("%w: Job listing before_id must be positive", ErrInvalidRequest)
		}
		query = query.Where("id < ?", *filter.BeforeId)
	}
	var rows []*jobRow
	if err := query.Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list job catalog failed, %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	jobs := jobSnapshots(rows)
	if err := e.hydrateJobs(ctx, jobs); err != nil {
		return nil, err
	}
	return &JobPage{Jobs: jobs, Revision: snapshot, HasMore: hasMore}, nil
}

func (e *Executor) listChangedJobs(ctx context.Context, filter *entity.JobFilter) (*JobPage, error) {
	// Incremental polling returns tombstones and cannot apply state stored in a removed Job Bundle.
	if filter.BeforeId != nil || filter.SnapshotRevision != nil {
		return nil, fmt.Errorf("%w: changed Job listing supports only a revision cursor and limit", ErrInvalidRequest)
	}
	if *filter.ChangedAfterRevision < 0 {
		return nil, fmt.Errorf("%w: changed Job listing requires a non-negative revision", ErrInvalidRequest)
	}
	limit, err := jobPageSize(filter.Limit)
	if err != nil {
		return nil, err
	}

	// Page through the unique revision order so concurrent same-millisecond changes remain distinct.
	query := e.readDB().WithContext(ctx).Unscoped().
		Where("revision > ?", *filter.ChangedAfterRevision).
		Order("revision ASC, id ASC").Limit(limit + 1)
	query = filterJobKind(query, filter)
	var rows []*jobRow
	if err := query.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list changed Job catalog failed, %w", err)
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	jobs := jobSnapshots(rows)

	// Deleted rows are complete tombstones; active rows still hydrate from their Job DB.
	for _, job := range jobs {
		if job.DeletedAtNS != 0 {
			continue
		}
		if err := e.hydrateJob(ctx, job); err != nil {
			return nil, err
		}
	}
	revision := *filter.ChangedAfterRevision
	if len(jobs) > 0 {
		revision = jobs[len(jobs)-1].Revision
	}
	return &JobPage{Jobs: jobs, Revision: revision, HasMore: hasMore}, nil
}

func filterJobKind(query *gorm.DB, filter *entity.JobFilter) *gorm.DB {
	if filter.Kind != nil {
		query = query.Where("kind = ?", *filter.Kind)
	}
	return query
}

func (e *Executor) hydrateJobs(ctx context.Context, jobs []*Job) error {
	for _, job := range jobs {
		if err := e.hydrateJob(ctx, job); err != nil {
			return err
		}
	}
	return nil
}

func jobSnapshots(rows []*jobRow) []*Job {
	jobs := make([]*Job, 0, len(rows))
	for _, row := range rows {
		jobs = append(jobs, row.snapshot())
	}
	return jobs
}

func (e *Executor) hydrateJob(ctx context.Context, job *Job) error {
	// An idle observation must precede its durable read, never follow a read of the old result.
	job.Phase = e.jobPhase(job.ID)

	// Read the settled record or a conservative snapshot of the still-active attempt.
	db, closeDB, err := e.openStateDB(job.ID)
	if err != nil {
		return err
	}
	defer closeDB()
	record := new(JobRecord)
	if err := db.WithContext(ctx).First(record, singletonJobID).Error; err != nil {
		return fmt.Errorf("read Job DB failed, id=%d, %w", job.ID, err)
	}
	job.Error = record.Error
	job.Status = record.Status
	job.Priority = record.Priority
	job.Checkpoint = record.Checkpoint
	if facts, registered := jobFactsOf(job.Kind); registered && facts.TargetName != nil {
		job.TargetName = facts.TargetName(ctx, e, db)
	}
	return nil
}

// jobPhase retains the attempt's last working stage until its complete settlement is published.
func (e *Executor) jobPhase(jobID int64) entity.JobPhase {
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()
	if current := e.attempts[jobID]; current != nil {
		return current.phase
	}
	return entity.JobPhase_JOB_PHASE_UNSPECIFIED
}

func (e *Executor) EnsureJobWorkPath(_ context.Context, jobID int64) (string, error) {
	workPath := e.jobWorkPath(jobID)
	if err := os.MkdirAll(workPath, 0o755); err != nil {
		return "", fmt.Errorf("create job directory failed, path=%q, %w", workPath, err)
	}
	return workPath, nil
}

func (e *Executor) jobWorkPath(jobID int64) string {
	return filepath.Join(e.paths.Work, "jobs", strconv.FormatInt(jobID, 10))
}

func uniqueIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	result := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func jobPageSize(limit *int64) (int, error) {
	if limit == nil {
		return defaultJobPageSize, nil
	}
	if *limit <= 0 || *limit > maxJobPageSize {
		return 0, usertext.With(fmt.Errorf("%w: Job page limit must be between 1 and %d, limit=%d", ErrInvalidRequest, maxJobPageSize, *limit), "This page size is not valid. Use a limit from 1 to %d.", maxJobPageSize)
	}
	return int(*limit), nil
}

func (e *Executor) cleanupFailedJob(ctx context.Context, jobID int64) error {
	// Keep the runner reachable until it has released every file owned by failed creation.
	ctx = context.WithoutCancel(ctx)
	e.runnersLock.Lock()
	runner := e.runners[jobID]
	e.runnersLock.Unlock()
	if runner != nil {
		if err := runner.Close(); err != nil {
			return fmt.Errorf("close failed Job runner, id=%d, %w", jobID, err)
		}
		e.removeRunner(jobID)
	}

	// Attempt every removal so one failure does not strand the other owned records; report each failure.
	var result error
	if err := os.RemoveAll(e.jobWorkPath(jobID)); err != nil {
		result = errors.Join(result, fmt.Errorf("remove failed Job bundle, id=%d, %w", jobID, err))
	}
	if err := e.db.WithContext(ctx).Unscoped().Delete(&jobRow{}, jobID).Error; err != nil {
		result = errors.Join(result, fmt.Errorf("remove failed Job catalog entry, id=%d, %w", jobID, err))
	}
	return result
}

// publishJobProjection makes a Job's durable change visible to catalog readers under a new revision.
func (e *Executor) publishJobProjection(ctx context.Context, jobID int64) error {
	return e.withNextJobRevision(func(revision int64) (bool, error) {
		result := e.db.WithContext(ctx).Model(&jobRow{}).Where("id = ?", jobID).Update("revision", revision)
		return result.RowsAffected > 0, result.Error
	})
}
