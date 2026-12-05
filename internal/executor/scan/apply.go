package scan

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// Apply applies a READY Media Scan's result to the Library in one attempt. The choices are checked
// against the result before the attempt starts; a failed or canceled attempt returns the Job to
// READY with its result kept.
func (s *service) Apply(ctx context.Context, req *entity.ApplyScanJobRequest) (*entity.ApplyScanJobResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("Scan apply request is missing")
	}
	request := proto.Clone(req).(*entity.ApplyScanJobRequest)
	if err := s.useRunner(ctx, request.Id, func(r *runner) error {
		_, _, err := r.applyPlan(ctx, request)
		return err
	}); err != nil {
		return nil, err
	}
	err := executor.StartJob(ctx, s.exe, request.Id, entity.JobKind_JOB_KIND_SCAN, func(ctx context.Context, r *runner) error {
		return r.apply(ctx, request)
	})
	return &entity.ApplyScanJobResponse{}, err
}

// resultKinds counts the kinds of change a Media Scan's result holds that applying may offer a
// choice for.
type resultKinds struct {
	changed, likelyDamaged, vanished, unread int64
}

func kindsOf(results resultCounts) resultKinds {
	likely := results.findings[entity.ScanFinding_SCAN_FINDING_MISMATCH]
	return resultKinds{
		changed: results.changes[entity.ScanChange_SCAN_CHANGE_CHANGED] - likely, likelyDamaged: likely,
		vanished: results.changes[entity.ScanChange_SCAN_CHANGE_REMOVED], unread: results.unread,
	}
}

// applyPlan reads what applying needs and checks the request against it: only a Media Scan that
// identified its medium can be applied, and on Media that can change in place every kind of change
// the result holds needs one of its two choices. The copies an incomplete read did not reach need a
// choice on every recorded medium. Any other choice is refused.
func (r *runner) applyPlan(ctx context.Context, req *entity.ApplyScanJobRequest) (*Config, mediapkg.Capabilities, error) {
	var config Config
	if err := r.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return nil, mediapkg.Capabilities{}, err
	}
	if config.Spec.GetTarget() == nil {
		return nil, mediapkg.Capabilities{}, fmt.Errorf("%w: only a Media Scan's result is applied", executor.ErrInvalidRequest)
	}
	if config.Media == nil {
		return nil, mediapkg.Capabilities{}, fmt.Errorf("%w: the Scan has not identified its medium", executor.ErrInvalidRequest)
	}
	capabilities, err := mediapkg.CapabilitiesForProfile(config.Media.Profile)
	if err != nil {
		return nil, mediapkg.Capabilities{}, err
	}
	r.lock.Lock()
	results, err := r.lockedResults(ctx)
	r.lock.Unlock()
	if err != nil {
		return nil, mediapkg.Capabilities{}, err
	}
	kinds := kindsOf(results)
	recorded := config.Media.MediaId > 0
	mutable := capabilities.Mutable && recorded
	for _, choice := range []struct {
		name    string
		value   int32
		valid   bool
		copies  int64
		offered bool
	}{
		{"changed", int32(req.Changed), entity.ScanContentChoice_name[int32(req.Changed)] != "", kinds.changed, mutable},
		{"likely_damaged", int32(req.LikelyDamaged), entity.ScanContentChoice_name[int32(req.LikelyDamaged)] != "", kinds.likelyDamaged, mutable},
		{"vanished", int32(req.Vanished), entity.ScanVanishedChoice_name[int32(req.Vanished)] != "", kinds.vanished, mutable},
		{"unread", int32(req.Unread), entity.ScanUnreadChoice_name[int32(req.Unread)] != "", kinds.unread, recorded},
	} {
		required := choice.offered && choice.copies > 0
		switch {
		case !choice.valid:
			return nil, mediapkg.Capabilities{}, fmt.Errorf("%w: invalid %s choice", executor.ErrInvalidRequest, choice.name)
		case required && choice.value == 0:
			return nil, mediapkg.Capabilities{}, fmt.Errorf("%w: the result has %d %s copies; choose how to apply them", executor.ErrInvalidRequest, choice.copies, choice.name)
		case !required && choice.value != 0:
			return nil, mediapkg.Capabilities{}, fmt.Errorf("%w: the result offers no %s choice", executor.ErrInvalidRequest, choice.name)
		}
	}
	return &config, capabilities, nil
}

// apply is the attempt that applies the result in one Library transaction, after setting aside the
// entries that cannot be applied, then completes the Job.
func (r *runner) apply(ctx context.Context, req *entity.ApplyScanJobRequest) (returnErr error) {
	r.resetAttemptProgress()
	r.setPhase(entity.JobPhase_JOB_PHASE_PUBLISHING_SOURCE)
	defer func() {
		if returnErr != nil {
			r.setPhase(entity.JobPhase_JOB_PHASE_UNSPECIFIED)
		}
	}()
	config, capabilities, err := r.applyPlan(ctx, req)
	if err != nil {
		return err
	}
	r.logInfo("Scan result applied with choices", logrus.Fields{"changed": req.Changed.String(), "likely_damaged": req.LikelyDamaged.String(),
		"vanished": req.Vanished.String(), "unread": req.Unread.String()})

	// The Library transaction must not be interrupted halfway by a cancellation it can still finish.
	media := config.Media
	setAside := 0
	if media.MediaId == 0 {
		// The new record takes the name the Scan settled and keeps the key a Tape was read with.
		stored, err := r.exe.Lib().CommitMedia(context.WithoutCancel(ctx), &library.Media{
			Kind: media.Profile.MediaKind(), Identity: media.Identity, Name: media.Name, Profile: media.Profile,
			CapacityBytes: media.CapacityBytes,
		}, r.newMediaFiles)
		if err != nil {
			return err
		}
		media = proto.Clone(media).(*entity.ScanMedia)
		media.MediaId = stored.ID
		if err := r.db.WithContext(context.WithoutCancel(ctx)).Model(config).Update("media", media).Error; err != nil {
			return err
		}
	} else {
		// An entry the Library would refuse, such as an added path another copy holds, is left out and
		// logged; the transaction applies the rest, and a failure inside it still fails the apply.
		applications, skipped, err := r.exe.Lib().CheckScan(ctx, media.MediaId, r.applications(capabilities, req))
		if err != nil {
			return err
		}
		setAside = len(skipped)
		for _, entry := range skipped {
			r.logResult("Scan result entry not applied", time.Time{}, errors.New(entry.Reason), logrus.Fields{"path": entry.Path})
		}
		if _, err := r.exe.Lib().ApplyScan(context.WithoutCancel(ctx), media.MediaId, r.job.ID, applications); err != nil {
			return err
		}
	}
	if err := r.exe.UpdateJobStatus(context.WithoutCancel(ctx), r.job.ID, entity.JobStatus_JOB_STATUS_READY, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return err
	}
	r.logInfo("Scan result applied", logrus.Fields{"set_aside": setAside})
	r.setPhase(entity.JobPhase_JOB_PHASE_COMPLETED)
	return nil
}

// newMediaFiles yields every readable file of a medium without a record, in path order, as a new
// healthy copy; a file whose read failed has no content to record and stays only in the result.
func (r *runner) newMediaFiles(ctx context.Context, yield func(*library.MediaFile) error) error {
	checked := time.Now()
	var after string
	for {
		var rows []*Entry
		if err := r.db.WithContext(ctx).Where("location_id = 0 AND path > ? AND matched_change = ?", after, entity.ScanChange_SCAN_CHANGE_ADDED).
			Order("path").Limit(batchSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			mtime := time.Unix(0, row.ObservedDetail.GetMtimeNs())
			if err := yield(&library.MediaFile{Path: row.Path, Size: row.ObservedSize, StoredSize: row.ObservedStoredSize, Mode: fs.FileMode(row.ObservedDetail.GetMode()),
				ModTime: mtime, WriteTime: mtime, Hash: signatureHash(row.ObservedSignature), CheckedAtNS: checked.UnixNano(), HealthJobID: r.job.ID,
				StorageMetadata: row.ObservedDetail.GetStorage()}); err != nil {
				return err
			}
		}
		after = rows[len(rows)-1].Path
	}
}

// applications decides what applying does to each entry. On Media that cannot change in place a
// changed copy, likely damage included, is damaged and a vanished one missing, both keeping their
// records. On Media that can, each such kind follows the user's choice. New files are added as
// healthy, moved copies take their new path, and a copy the read found unreadable is unreadable. An
// unchanged copy records the mode and mtime the read observed and is healthy when the read returned
// its content, recording that content when the Library had none; a copy whose content was only
// known from a cache entry, or not at all, keeps its health. A copy an incomplete read did not reach
// keeps its record and health, or is marked unreadable, by the user's choice.
func (r *runner) applications(capabilities mediapkg.Capabilities, req *entity.ApplyScanJobRequest) library.ScanApplications {
	content := func(row *Entry) entity.ScanContentChoice {
		if !capabilities.Mutable {
			return entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED
		}
		if row.MatchedFinding == entity.ScanFinding_SCAN_FINDING_MISMATCH {
			return req.LikelyDamaged
		}
		return req.Changed
	}
	return func(ctx context.Context, additions bool, yield func(*library.ScanApplication) error) error {
		var after string
		for {
			var rows []*Entry
			query := r.db.WithContext(ctx).Where("location_id = 0 AND path > ?", after)
			if additions {
				query = query.Where("matched_change = ?", entity.ScanChange_SCAN_CHANGE_ADDED)
			} else {
				query = query.Where("matched_change != ?", entity.ScanChange_SCAN_CHANGE_ADDED)
			}
			if err := query.Order("path").Limit(batchSize).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				return nil
			}
			for _, row := range rows {
				// An entry other than an addition without a recorded copy, such as a file whose read failed, has nothing to apply to.
				if !additions && row.MatchedDetail.GetPositionId() == 0 {
					continue
				}
				application := applicationOf(row, capabilities, req, content)
				if application == nil {
					continue
				}
				if err := yield(application); err != nil {
					return err
				}
			}
			after = rows[len(rows)-1].Path
		}
	}
}

func applicationOf(row *Entry, capabilities mediapkg.Capabilities, req *entity.ApplyScanJobRequest,
	content func(*Entry) entity.ScanContentChoice) *library.ScanApplication {
	// Only a copy whose content the read found unchanged takes the observed placement; a changed one
	// keeps its record as it was unless the user takes the current content.
	application := &library.ScanApplication{PositionID: row.MatchedDetail.GetPositionId()}
	switch row.MatchedChange {
	case entity.ScanChange_SCAN_CHANGE_ADDED, entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanChange_SCAN_CHANGE_MOVED,
		entity.ScanChange_SCAN_CHANGE_UNCHANGED:
		application.Entry = row.ToEntity()
	}
	read := row.ObservedDetail.GetCheckedAtNs() > 0 && !readFailed(row)
	healthy := entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED
	if read {
		healthy = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	}
	switch {
	case row.MatchedFinding == entity.ScanFinding_SCAN_FINDING_UNREADABLE:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_UNREADABLE
	case row.MatchedFinding == entity.ScanFinding_SCAN_FINDING_MISSING:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_MISSING
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_ADDED:
		application.Action = library.ScanAdd
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_UNCHANGED && read && len(row.MatchedDetail.GetPrior().GetSignature()) == 0:
		// A copy recorded without content has nothing to differ from: it takes what the read found.
		application.Action = library.ScanReplace
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_UNCHANGED:
		application.Action, application.Health = library.ScanUpdate, healthy
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_MOVED:
		application.Action, application.Health = library.ScanMove, healthy
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_CHANGED:
		application.Action, application.Health, application.Entry = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_DAMAGED, nil
		if content(row) == entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT {
			application.Action, application.Health, application.Entry = library.ScanReplace, entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED, row.ToEntity()
		}
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_MISSING
		if capabilities.Mutable && req.Vanished == entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE {
			application.Action, application.Health = library.ScanRemove, entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED
		}
	case unreadResult(row.MatchedChange, row.MatchedFinding) && req.Unread == entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE:
		// A copy the read did not reach is unreadable only by the user's choice, keeping its record.
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_UNREADABLE
	default:
		return nil
	}
	return application
}
