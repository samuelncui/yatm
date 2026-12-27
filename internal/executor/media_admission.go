package executor

import (
	"context"
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	discmedia "github.com/samuelncui/yatm/internal/device/disc"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// CheckReadTarget checks the parts of a Restore or Media Scan target that do not depend on the hardware or
// the Library. The Job fills in the expected Media from its own records, so a client sends none. Only a
// Media Scan of a Tape takes a profile, for a Tape without a Library record. A failure is a request error.
// It returns the target the flows use, a copy with the device trimmed; the caller's message is not changed.
func CheckReadTarget(target *entity.ReadMediaTarget, scan bool) (*entity.ReadMediaTarget, error) {
	if target == nil {
		return nil, fmt.Errorf("%w: read Media target is missing", ErrInvalidRequest)
	}
	target = proto.Clone(target).(*entity.ReadMediaTarget)
	target.Device = strings.TrimSpace(target.Device)
	if err := checkReadTarget(target, scan); err != nil {
		return nil, err
	}
	return target, nil
}

func checkReadTarget(target *entity.ReadMediaTarget, scan bool) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
	}
	if target.Device == "" {
		return invalid("read Media device is empty")
	}
	if target.ExpectedMediaId != 0 || target.ExpectedIdentity != "" || target.ExpectedProfile != nil {
		return invalid("a read target takes no expected Media; the Job fills it in")
	}
	switch target.Kind {
	case entity.MediaKind_MEDIA_KIND_TAPE, entity.MediaKind_MEDIA_KIND_VOLUME, entity.MediaKind_MEDIA_KIND_DISC:
	default:
		return invalid("read Media kind is unsupported, kind=%s", target.Kind)
	}
	if target.Kind != entity.MediaKind_MEDIA_KIND_VOLUME && target.ScriptGroup != "" {
		return invalid("only a Volume takes a Script group")
	}
	if target.Profile != nil && !(scan && target.Kind == entity.MediaKind_MEDIA_KIND_TAPE) {
		if scan {
			return invalid("only a Tape takes a profile")
		}
		return invalid("a Restore reads recorded Media and takes no profile")
	}
	if target.Profile != nil && target.Profile.GetTape() == nil {
		return invalid("a Tape Scan takes a Tape profile")
	}
	return nil
}

// OpenReadSession opens the Backend read Session of one Job attempt from the Media expectation the
// Job froze on target, without reading the Library. The Job identifies the Media first: it admits
// the Library record against its own frozen facts and passes the record's current name, which the
// Tape scripts receive. A Media Scan of a medium without a record expects Media ID zero. A Tape's
// caller identified it while holding its drive and passes the result.
func (e *Executor) OpenReadSession(
	ctx context.Context, jobID int64, logger *logrus.Logger, mediaWait func(bool), target *entity.ReadMediaTarget, name string,
	identified *devicepkg.Identification,
) (mediapkg.ReadSession, error) {
	if target == nil || target.Kind != target.ExpectedProfile.MediaKind() || target.ExpectedMediaId < 0 || target.ExpectedIdentity == "" || target.ExpectedProfile.MediaKind() == entity.MediaKind_MEDIA_KIND_UNSPECIFIED {
		return nil, fmt.Errorf("Media read requires frozen Media expectations")
	}
	attempt, err := e.newAttempt(jobID, logger, mediaWait, target.Kind)
	if err != nil {
		return nil, err
	}
	if settings, err := JobExecutionSettings(ctx); err == nil {
		attempt.Buffer = NewBuffers(settings).Packed().Media
	}
	backend, err := e.backends().For(target.Kind, target.ExpectedProfile)
	if err != nil {
		return nil, err
	}
	return backend.OpenRead(ctx, attempt, target, &mediapkg.Descriptor{
		ID: target.ExpectedMediaId, Kind: target.ExpectedProfile.MediaKind(), Identity: target.ExpectedIdentity,
		Name: name, Profile: target.ExpectedProfile,
	}, identified)
}

// CheckWriteTarget checks every part of an Archive Media target that needs neither the hardware nor a
// Library record: which fields a kind takes, which modes it allows, and the form of the values (a Tape's
// barcode and format, a name, the compression choice). What depends on the stored record, such as an
// APPEND profile equal to the registered one, is checked by the attempt. A failure is a request error and
// starts no attempt. It returns the target the flows use, a copy with the device, identity and name
// trimmed; the caller's message is not changed.
func CheckWriteTarget(target *entity.ArchiveMediaTarget) (*entity.ArchiveMediaTarget, error) {
	if target == nil {
		return nil, fmt.Errorf("%w: archive Media target is missing", ErrInvalidRequest)
	}
	target = proto.Clone(target).(*entity.ArchiveMediaTarget)
	target.Device, target.Identity, target.Name = strings.TrimSpace(target.Device), strings.TrimSpace(target.Identity), strings.TrimSpace(target.Name)
	if err := checkWriteTarget(target); err != nil {
		return nil, err
	}
	return target, nil
}

func checkWriteTarget(target *entity.ArchiveMediaTarget) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
	}
	if target.Device == "" {
		return invalid("archive Media device is empty")
	}
	if target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT && target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND {
		return invalid("archive Media mode is FORMAT or APPEND, mode=%s", target.Mode)
	}
	if target.Kind != entity.MediaKind_MEDIA_KIND_VOLUME && target.ScriptGroup != "" {
		return invalid("only a Volume takes a Script group")
	}
	if target.Kind != entity.MediaKind_MEDIA_KIND_DISC && target.ReadBack != nil {
		return invalid("only a Disc takes read_back")
	}
	if target.SeriesId != nil && target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		return invalid("only a FORMAT chooses a Media series; an APPEND continues the series of its Media")
	}
	if target.SeriesId != nil && *target.SeriesId <= 0 {
		return invalid("Media series ID must be positive, id=%d", *target.SeriesId)
	}
	if err := validateWriteCompression(target.Compression); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	switch target.Kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		if err := checkTapeWriteShape(target); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		if target.Profile != nil {
			return invalid("a Volume write takes no profile")
		}
		if target.Name != "" {
			if err := entity.ValidatePathComponent(target.Name); err != nil {
				return usertext.With(invalid("invalid Volume name, %v", err), "The Volume name is not valid. Use a name of at most 255 bytes without a slash.")
			}
		}
		if target.Mode == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT && target.Identity != "" {
			return invalid("formatting a Volume disk takes no identity; the new filesystem names the Volume")
		}
	case entity.MediaKind_MEDIA_KIND_DISC:
		if target.Profile != nil {
			return invalid("a Disc write takes no profile")
		}
		if target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
			return invalid("a Disc is always burned new; its mode is FORMAT")
		}
		if target.Identity != "" {
			return invalid("a Disc write takes no identity")
		}
		if target.ReadBack == nil {
			return invalid("burn Disc requires read_back")
		}

		// A Disc's name is its volume label.
		if err := discmedia.ValidateLabel(target.Name); err != nil {
			return usertext.With(invalid("burn Disc name is invalid, %v", err), "The Disc name is not valid. Use at most %d bytes and no control characters.", discmedia.LabelLimit)
		}
	default:
		return invalid("archive Media kind is unsupported, kind=%s", target.Kind)
	}
	return nil
}

// IdentifyDevice leases the device a Restore or Media Scan reads and identifies the medium it holds,
// their first step; a write's Backend does both itself. A Volume's Hard disk is also checked under
// its lease. A medium that reports no identity fails, as neither flow can select its record without
// one. mediaWait reports the attempt waiting for the device and is called with false once the wait
// ends; nil reports nothing.
func (e *Executor) IdentifyDevice(ctx context.Context, jobID int64, kind entity.MediaKind, device string,
	mediaWait func(bool), logger *logrus.Logger,
) (*devicepkg.Identification, error) {
	// Find the kind's devices and the attempt's leases.
	devices, err := e.devicesOf(kind)
	if err != nil {
		return nil, err
	}
	attempt, err := e.newAttempt(jobID, logger, mediaWait, kind)
	if err != nil {
		return nil, err
	}

	// Wait for the device under the attempt's lease; the caller publishes its waiting phase meanwhile.
	err = attempt.AcquireDevice(ctx, func(ctx context.Context, onWait func()) error {
		return devices.Acquire(ctx, attempt.Leases, device, onWait)
	})
	if err != nil {
		return nil, err
	}

	// Identify the medium the device holds, under the lease.
	identified, err := devices.Identify(ctx, attempt.Leases, device, logger)
	if err != nil {
		return nil, err
	}
	if identified.Identity == "" {
		return nil, usertext.With(fmt.Errorf("the loaded medium reports no identity, device=%q", device), "YATM cannot read an identity from the loaded medium. Load the correct medium, and try again.")
	}
	return identified, nil
}

// OpenWriteSession opens the write of one Archive Media choice for a Job attempt, which CheckWriteTarget
// has already accepted. The picker chooses the Backend; a Tape APPEND looks its record up once to pick
// the Backend by the registered format, and the Backend holds the device and looks the record up again
// under the lease, so FORMAT and APPEND eligibility stays valid for the Session. configure adds what only
// the Job knows of the write, its Media series facts, to the attempt.
func (e *Executor) OpenWriteSession(
	ctx context.Context, jobID int64, logger *logrus.Logger, mediaWait func(bool), target *entity.ArchiveMediaTarget,
	configure ...func(*mediapkg.Attempt),
) (mediapkg.WriteSession, error) {
	// Freeze the write's Compression and the attempt's values before any device is waited for.
	compression, err := e.writeCompression(ctx, target.GetCompression())
	if err != nil {
		return nil, err
	}
	attempt, err := e.newAttempt(jobID, logger, mediaWait, target.Kind)
	if err != nil {
		return nil, err
	}
	attempt.Compression = compression
	if settings, err := JobExecutionSettings(ctx); err == nil {
		attempt.Buffer = NewBuffers(settings).Packed().Media
	}
	for _, apply := range configure {
		apply(attempt)
	}

	// The Backend holds the device before it opens the write.
	backend, err := e.backends().ForWrite(ctx, attempt, target)
	if err != nil {
		return nil, err
	}
	return backend.OpenWrite(ctx, attempt, target)
}
