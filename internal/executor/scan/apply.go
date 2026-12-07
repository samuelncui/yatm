package scan

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// applyResult applies a Media Scan's result, once its Session confirmed the medium, to the Library in
// one transaction. A medium without a record gets one with every readable file as a healthy copy;
// on a recorded medium the entries the Library would refuse are set aside first. The caller passes a
// context that a cancellation does not interrupt halfway. A read that stopped before it read any new
// file creates no record.
func (r *runner) applyResult(ctx context.Context, config *Config, stopped bool) error {
	r.setPhase(entity.JobPhase_JOB_PHASE_PUBLISHING_SOURCE)
	media := config.Media
	if media.MediaId == 0 && stopped {
		var added int64
		if err := r.db.WithContext(ctx).Model(&Entry{}).Where("location_id = 0 AND matched_change = ?", entity.ScanChange_SCAN_CHANGE_ADDED).
			Limit(1).Count(&added).Error; err != nil {
			return err
		}
		if added == 0 {
			r.logInfo("The read stopped before it read a file, so the medium gets no record", logrus.Fields{"identity": media.Identity})
			return nil
		}
	}
	if media.MediaId == 0 {
		// The new record takes the name the Scan settled and keeps the key a Tape was read with; the
		// Scan's Media record, written when the read ends, names it.
		requested := &library.Media{
			Kind: media.Profile.MediaKind(), Identity: media.Identity, Name: media.Name, Profile: media.Profile,
			CapacityBytes: media.CapacityBytes,
		}
		_, err := r.exe.Lib().CommitMedia(ctx, requested, r.newMediaFiles)
		// A failure keeps the committed batches and the record they created, so the Scan names that
		// record either way.
		if requested.ID != 0 {
			media = proto.Clone(media).(*entity.ScanMedia)
			media.MediaId = requested.ID
			if updateErr := r.db.WithContext(ctx).Model(config).Update("media", media).Error; updateErr != nil {
				return errors.Join(err, updateErr)
			}
			config.Media = media
		}
		if err != nil {
			return err
		}
		r.logInfo("Scan result applied", logrus.Fields{"media_id": media.MediaId, "set_aside": 0})
		return nil
	}

	// An entry the Library would refuse, such as an added path another copy holds or an observation
	// that is no regular file, is left out and logged; the transaction applies the rest, and a failure
	// inside it still fails the Scan.
	capabilities, err := mediapkg.CapabilitiesForProfile(media.Profile)
	if err != nil {
		return err
	}
	applications, skipped, err := r.exe.Lib().CheckScan(ctx, media.MediaId, r.applications(capabilities))
	if err != nil {
		return err
	}
	for _, entry := range skipped {
		r.logResult("Scan result entry not applied", time.Time{}, errors.New(entry.Reason), logrus.Fields{"path": entry.Path})
	}
	if _, err := r.exe.Lib().ApplyScan(ctx, media.MediaId, r.job.ID, applications); err != nil {
		return err
	}
	r.logInfo("Scan result applied", logrus.Fields{"media_id": media.MediaId, "set_aside": len(skipped)})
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

// applications decides what applying does to each entry (applicationOf). A pending difference
// records the check this apply makes.
func (r *runner) applications(capabilities mediapkg.Capabilities) library.ScanApplications {
	checked := &entity.PositionHealthDetail{CheckedAtNs: time.Now().UnixNano(), JobId: r.job.ID}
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
				application := applicationOf(row, capabilities.Mutable, checked)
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

// applicationOf decides what applying does to one entry. On Media that cannot change in place a
// changed copy is damaged and a vanished one missing, both keeping their records. On Media that can,
// other content behind an unchanged size and mtime is damaged too, while any other changed copy and a
// vanished one become pending differences the user resolves later, keeping their records and
// placement; a pending changed copy keeps what the read found in its health detail. New files are
// added as healthy, moved copies take their new path, and a copy the read found unreadable is
// unreadable. An unchanged copy records the mode and mtime the read observed and is healthy when the
// read returned its content, recording that content when the Library had none; a copy whose content
// was only known from a cache entry, or not at all, keeps its health. A copy the read did not reach
// keeps its record and health.
func applicationOf(row *Entry, mutable bool, checked *entity.PositionHealthDetail) *library.ScanApplication {
	// Only a copy whose content the read found unchanged takes the observed placement; a changed one
	// keeps its record as it was.
	application := &library.ScanApplication{PositionID: row.MatchedDetail.GetPositionId()}
	switch row.MatchedChange {
	case entity.ScanChange_SCAN_CHANGE_ADDED, entity.ScanChange_SCAN_CHANGE_MOVED, entity.ScanChange_SCAN_CHANGE_UNCHANGED:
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
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_CHANGED && (!mutable || row.MatchedFinding == entity.ScanFinding_SCAN_FINDING_MISMATCH):
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_DAMAGED
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_CHANGED:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED
		application.Detail = &entity.PositionHealthDetail{CheckedAtNs: checked.CheckedAtNs, JobId: checked.JobId, Observed: &entity.PositionObservation{
			Signature: row.ObservedSignature, SizeBytes: row.ObservedSize, Mode: row.ObservedDetail.GetMode(), MtimeNs: row.ObservedDetail.GetMtimeNs(),
			StoredSizeBytes: row.ObservedStoredSize, Storage: row.ObservedDetail.GetStorage(),
		}}
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED && !mutable:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_MISSING
	case row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED:
		application.Action, application.Health = library.ScanCheck, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED
	default:
		return nil
	}
	return application
}
