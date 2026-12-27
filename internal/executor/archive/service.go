package archive

import (
	"context"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

var _ entity.ArchiveJobServiceServer = (*service)(nil)

type service struct {
	entity.UnimplementedArchiveJobServiceServer

	exe *executor.Executor
	// closing keeps two requests from each creating a Job that closes one Media series.
	closing sync.Mutex
}

func registerService(server grpc.ServiceRegistrar, exe *executor.Executor) {
	entity.RegisterArchiveJobServiceServer(server, &service{exe: exe})
}

func (s *service) Estimate(ctx context.Context, req *entity.EstimateArchiveJobRequest) (*entity.EstimateArchiveJobResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("archive selection is required")
	}
	if err := validateTargetMediaCount(req.TargetMediaCount); err != nil {
		return nil, err
	}
	result, err := s.exe.InspectSelections(ctx, &entity.SelectionInspection{Selections: req.Selections, TargetMediaCount: req.TargetMediaCount})
	if err != nil {
		return nil, err
	}
	return &entity.EstimateArchiveJobResponse{Result: result}, nil
}

func (s *service) Create(ctx context.Context, req *entity.CreateArchiveJobRequest) (*entity.CreateArchiveJobResponse, error) {
	// Reject incomplete requests and force policies that have no Preview consumer.
	if req == nil || req.Spec == nil {
		return nil, fmt.Errorf("archive job spec is missing")
	}
	if err := validateTargetMediaCount(req.Spec.TargetMediaCount); err != nil {
		return nil, err
	}
	if req.Spec.CloseSeriesId != nil {
		return s.createClosing(ctx, req)
	}
	policy := req.PreviewPolicy
	if policy == entity.PreviewPolicy_PREVIEW_POLICY_UNSPECIFIED {
		policy = entity.PreviewPolicy_PREVIEW_POLICY_NONE
	}
	if _, ok := entity.PreviewPolicy_name[int32(policy)]; !ok {
		return nil, fmt.Errorf("invalid Preview policy")
	}
	if policy == entity.PreviewPolicy_PREVIEW_POLICY_NONE && req.ForceRehash {
		return nil, fmt.Errorf("force rehash requires Preview generation")
	}
	if policy != entity.PreviewPolicy_PREVIEW_POLICY_NONE {
		if s.exe.Previews() == nil {
			return nil, fmt.Errorf("Preview module is not configured")
		}
		if err := s.exe.Previews().CheckGeneration(ctx); err != nil {
			return nil, err
		}
	}
	// Preserve selected identities until the created Job is visible to catalog maintenance.
	if err := s.exe.Lib().FreezeSelections(ctx, req.Spec.Selections); err != nil {
		return nil, err
	}
	if err := s.exe.Lib().ValidateOriginalSelections(ctx, req.Spec.Selections); err != nil {
		return nil, err
	}

	// Create the common Job record and the complete Archive schema together.
	config := &Config{ID: 1, Spec: req.Spec}
	if policy != entity.PreviewPolicy_PREVIEW_POLICY_NONE {
		config.CompanionPreview = &entity.ArchiveCompanionPreview{Spec: &entity.ScanJobSpec{SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY,
			ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY, PreviewPolicy: policy,
			// The companion Scan follows the Archive's signature cache choice.
			WriteSignatureCache: req.Spec.WriteSignatureCache}}
		if req.ForceRehash {
			config.CompanionPreview.Spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
		}
	}
	return s.createJob(ctx, req.Priority, config)
}

func (s *service) createJob(ctx context.Context, priority int64, config *Config) (*entity.CreateArchiveJobResponse, error) {
	job, err := s.exe.CreateJob(ctx, entity.JobKind_JOB_KIND_ARCHIVE, priority, func(db *gorm.DB) error {
		if err := ensureSchema(ctx, db); err != nil {
			return fmt.Errorf("create archive schema failed, %w", err)
		}
		if err := db.Create(config).Error; err != nil {
			return fmt.Errorf("create archive config failed, %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &entity.CreateArchiveJobResponse{Job: job.ToEntity()}, nil
}

// createClosing creates a Job that closes a Media series. It has no files, so nothing to preview, and it
// is the only unfinished one of its series.
func (s *service) createClosing(ctx context.Context, req *entity.CreateArchiveJobRequest) (*entity.CreateArchiveJobResponse, error) {
	invalid := func(reason string) error { return fmt.Errorf("%w: %s", executor.ErrInvalidRequest, reason) }
	spec := req.Spec
	switch {
	case *spec.CloseSeriesId <= 0:
		return nil, invalid("the Media series to close needs a positive ID")
	case len(spec.Selections) > 0 || spec.TargetMediaCount != nil:
		return nil, invalid("an Archive closes a Media series or archives a selection, not both")
	case req.ForceRehash || req.PreviewPolicy > entity.PreviewPolicy_PREVIEW_POLICY_NONE:
		return nil, invalid("an Archive that closes a Media series has no files to preview")
	}
	if _, err := s.exe.ClosingShards(ctx, *spec.CloseSeriesId); err != nil {
		return nil, err
	}

	// The check and the new Job are one step for other requests.
	s.closing.Lock()
	defer s.closing.Unlock()
	unfinished, err := s.unfinishedClosing(ctx, *spec.CloseSeriesId)
	if err != nil {
		return nil, err
	}
	if unfinished != 0 {
		return nil, usertext.With(fmt.Errorf("%w, Archive Job %d already closes series_id=%d; continue or delete it", executor.ErrSeriesBusy, unfinished, *spec.CloseSeriesId), "Archive Job %d already closes this Media series. Continue that Job, or delete it.", unfinished)
	}
	return s.createJob(ctx, req.Priority, &Config{ID: 1, Spec: spec})
}

// unfinishedClosing returns the Job that closes the series and is neither completed nor failed, 0 for
// none. Only the Jobs' own bundles say what they do, so it reads each Archive's.
func (s *service) unfinishedClosing(ctx context.Context, seriesID int64) (int64, error) {
	for before := int64(0); ; {
		id, err := s.exe.LatestJobID(ctx, entity.JobKind_JOB_KIND_ARCHIVE, before)
		if err != nil || id == 0 {
			return 0, err
		}
		before = id
		var config Config
		if _, err := s.exe.ReadJobConfig(ctx, id, entity.JobKind_JOB_KIND_ARCHIVE, &config); err != nil {
			return 0, err
		}
		if config.Spec.GetCloseSeriesId() != seriesID {
			continue
		}
		job, err := s.exe.GetJob(ctx, id)
		if err != nil {
			return 0, err
		}
		switch job.Status {
		case entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_READY:
			return id, nil
		}
	}
}

func (s *service) WriteMedia(ctx context.Context, req *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
	target, err := executor.CheckWriteTarget(req.GetTarget())
	if err != nil {
		return nil, err
	}
	if err := s.checkClosingTarget(ctx, req.Id, target); err != nil {
		return nil, err
	}
	req = &entity.WriteArchiveMediaRequest{Id: req.Id, Target: target}

	// Start one asynchronous Archive Media attempt through the common executor lifecycle.
	if err := executor.StartJob(ctx, s.exe, req.Id, entity.JobKind_JOB_KIND_ARCHIVE, func(runCtx context.Context, runner *jobArchiveRunner) error {
		return runner.writeMedia(runCtx, req)
	}); err != nil {
		return nil, err
	}
	return &entity.WriteArchiveMediaResponse{}, nil
}

func (s *service) GetProgress(ctx context.Context, req *entity.GetArchiveJobProgressRequest) (*entity.GetArchiveJobProgressResponse, error) {
	// Read typed state and shared timing while excluding deletion and a new attempt.
	var reply *entity.GetArchiveJobProgressResponse
	err := s.useRunner(ctx, req.Id, func(runner *jobArchiveRunner) error {
		var config Config
		if err := runner.db.WithContext(ctx).First(&config, 1).Error; err != nil {
			return err
		}
		reply = &entity.GetArchiveJobProgressResponse{Progress: runner.progressSnapshot(), PreviewJobId: config.CompanionPreview.GetJobId(), PreviewError: config.CompanionPreview.GetError()}
		if config.Spec.TargetMediaCount != nil {
			reply.SkippedTargetReachedCount, reply.SkippedAlreadyOnMediaCount = &config.SkippedTargetReached, &config.SkippedAlreadyOnMedia
		}
		if err := runner.seriesProgress(ctx, &config, reply); err != nil {
			return err
		}
		return s.exe.ApplyAttemptProgress(ctx, req.Id, reply.Progress)
	})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// checkClosingTarget refuses a target that a Job closing a Media series does not take: each closing Media
// is a new one, and the Job names the series.
func (s *service) checkClosingTarget(ctx context.Context, id int64, target *entity.ArchiveMediaTarget) error {
	return s.useRunner(ctx, id, func(runner *jobArchiveRunner) error {
		config, err := runner.config(ctx)
		if err != nil || config.Spec.CloseSeriesId == nil {
			return err
		}
		if target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT || target.SeriesId != nil {
			return usertext.With(fmt.Errorf("%w: this Job closes Media series %d and writes only new Media, whose series it names itself",
				executor.ErrInvalidRequest, *config.Spec.CloseSeriesId), "This Job closes a Media series. Format a new Media, and do not select a series.")
		}
		return nil
	})
}

// seriesProgress adds the series facts the write dialog needs: the closing Media that comes next, or the
// default series of the next new Media while the Job waits for one.
func (a *jobArchiveRunner) seriesProgress(ctx context.Context, config *Config, reply *entity.GetArchiveJobProgressResponse) (err error) {
	if config.Spec.CloseSeriesId != nil {
		reply.CloseSeriesId = config.Spec.CloseSeriesId
		reply.NextClosingMedia, err = a.nextClosingMedia(ctx)
		return err
	}
	if a.Phase() != entity.JobPhase_JOB_PHASE_UNSPECIFIED {
		return nil
	}
	series, err := a.exe.Lib().DefaultSeries(ctx, a.previousMedia.Load())
	if err != nil || series == nil {
		return err
	}
	reply.DefaultSeriesId = &series.ID
	return nil
}

func (s *service) ListFiles(ctx context.Context, req *entity.ListArchiveJobFilesRequest) (*entity.ListArchiveJobFilesResponse, error) {
	var reply *entity.ListArchiveJobFilesResponse
	err := s.useRunner(ctx, req.Id, func(runner *jobArchiveRunner) error {
		var err error
		reply, err = runner.queryFiles(ctx, req)
		return err
	})
	if err != nil {
		return nil, err
	}
	return reply, nil
}

// validateTargetMediaCount accepts an absent target or one of at least one Media.
func validateTargetMediaCount(target *uint32) error {
	if target != nil && *target == 0 {
		return fmt.Errorf("%w: target Media count must be at least 1", executor.ErrInvalidRequest)
	}
	return nil
}

func (s *service) useRunner(ctx context.Context, id int64, use func(*jobArchiveRunner) error) error {
	return executor.UseJobRunner(ctx, s.exe, id, entity.JobKind_JOB_KIND_ARCHIVE, use)
}
