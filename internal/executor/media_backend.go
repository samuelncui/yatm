package executor

import (
	"context"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/sirupsen/logrus"
)

// backends is the picker of the Backends this Executor serves.
func (e *Executor) backends() *mediapkg.Backends {
	return &mediapkg.Backends{Disks: e.disks, Discs: e.discs, Tapes: e.tapes}
}

// DescribeUnrecordedMedia is the profile of a medium that has no Library record, from what identification
// reported and the profile the user gave, if any.
func (e *Executor) DescribeUnrecordedMedia(kind entity.MediaKind, identified *devicepkg.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error) {
	backend, err := e.backends().For(kind, given)
	if err != nil {
		return nil, err
	}
	return backend.Describe(identified, given)
}

// newAttempt freezes the values one Media operation of kind takes from the Executor.
func (e *Executor) newAttempt(jobID int64, logger *logrus.Logger, mediaWait func(bool), kind entity.MediaKind) (*mediapkg.Attempt, error) {
	leases, err := e.attemptLeases(jobID)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = logrus.New()
	}
	return &mediapkg.Attempt{
		JobID: jobID, Leases: leases, Logger: logger, Wait: mediaWait, Work: e.Paths().Work,
		Media: func(ctx context.Context, identity string) (*mediapkg.Descriptor, error) {
			stored, err := e.Lib().GetMediaByIdentity(ctx, kind, identity)
			return descriptorOf(stored), err
		},
		Recorded: func(ctx context.Context, mediaID int64) func(string) (mediapkg.PathEntry, error) {
			recorded := e.Lib().MediaPaths(ctx, mediaID)
			return func(path string) (mediapkg.PathEntry, error) {
				exists, directory, err := recorded(path)
				return mediapkg.PathEntry{Exists: exists, Directory: directory}, err
			}
		},
		TapeDir: func(ctx context.Context, barcode string) (string, error) {
			return e.EnsureTapeWorkPath(ctx, jobID, barcode)
		},
		TapeSettings:        e.tapeSettings,
		PreparedRead:        e.recordPreparedRead,
		PreparedReadPlanned: e.settlePreparedRead,
	}, nil
}

// tapeSettings reads the Device settings of a Tape drive from the snapshot the attempt froze at
// admission.
func (e *Executor) tapeSettings(ctx context.Context, device string) (*mediapkg.TapeSettings, error) {
	value, err := e.deviceSettings(ctx)
	if err != nil {
		return nil, err
	}
	defaults := entity.TapeDefaults(value, device)
	return &mediapkg.TapeSettings{
		ReadOrder: settingspkg.TapeDefaultReadOrder(defaults), PlanningBudget: settingspkg.TapeReadPlanningBudget(defaults),
		CapacityPollInterval: settingspkg.TapeCapacityPollInterval(defaults), MinimumGain: settingspkg.TapeSeedBaseSeconds,
		ReadParameters: func(report *entity.InspectDeviceResponse) (*entity.TapeReadParameters, string, string) {
			return settingspkg.SelectTapeReadParameters(value, device, report)
		},
	}, nil
}

func descriptorOf(value *library.Media) *mediapkg.Descriptor {
	if value == nil {
		return nil
	}

	// Convert persisted instants for the runtime boundary without inventing unknown dates.
	var created time.Time
	if value.CreatedAtNS != 0 {
		created = time.Unix(0, value.CreatedAtNS)
	}
	return &mediapkg.Descriptor{
		ID: value.ID, Kind: value.Kind, Identity: value.Identity, Name: value.Name, Profile: value.Profile,
		CreateTime:    created,
		CapacityBytes: value.CapacityBytes, WrittenBytes: value.WrittenBytes,
	}
}
