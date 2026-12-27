package media

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// The LTFS and tar Backends differ in where they write the data. These helpers hold what they share:
// the Device settings, the identity rule, the record lookup and admission of a Tape write, the
// descriptor of a new Tape, the unload after a failure and the prepared-read record. Each Backend
// composes them in the order its scripts require and runs its own Encrypt step; none takes a flag or
// mode.

// TapeSettings are the Device settings of one Tape drive as the attempt froze them at admission.
type TapeSettings struct {
	// ReadOrder is the read order the Device prefers.
	ReadOrder entity.TapeReadOrder
	// PlanningBudget bounds the whole-Tape planning of one read.
	PlanningBudget time.Duration
	// CapacityPollInterval is how often a write polls the remaining capacity; zero polls never.
	CapacityPollInterval time.Duration
	// MinimumGain is the least saving, in seconds, a planned read order must reach over LOGICAL.
	MinimumGain float64
	// ReadParameters chooses the read parameters for the loaded cartridge from the drive's report, and
	// returns them with their source and the reason a configured set does not apply.
	ReadParameters func(*entity.InspectDeviceResponse) (*entity.TapeReadParameters, string, string)
}

// checkTapeIdentity requires the identified cartridge to be the expected Tape.
func checkTapeIdentity(identified *device.Identification, expected string) error {
	return checkIdentity(identified.Identity, expected)
}

// checkTapeWriteIdentity requires the identified cartridge to be the target's Tape. Only a FORMAT
// accepts a cartridge that has no barcode yet; the user supplies the barcode it is given.
func checkTapeWriteIdentity(identified *device.Identification, target *entity.ArchiveMediaTarget) error {
	if target.GetMode() == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT && identified.Identity == "" {
		return nil
	}
	return checkTapeIdentity(identified, target.GetIdentity())
}

// lookupTape looks the registered record of the target's barcode up through the Attempt; it is nil for
// a barcode the Library does not hold. The caller holds the lease.
func lookupTape(ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget) (*Descriptor, error) {
	barcode, err := entity.NormalizeTapeBarcode(target.GetIdentity())
	if err != nil {
		return nil, err
	}
	return a.Media(ctx, barcode)
}

// holdTapeWrite holds the drive of an LTFS or tar write, then admits the write against the registered
// record of its barcode under the lease. It returns the resolved target and that record, nil for none.
func holdTapeWrite(
	ctx context.Context, a *Attempt, tapes *device.Tapes, target *entity.ArchiveMediaTarget,
	admit func(*entity.ArchiveMediaTarget, *Descriptor) (*entity.ArchiveMediaTarget, error),
) (*entity.ArchiveMediaTarget, *Descriptor, error) {
	if err := a.AcquireDevice(ctx, func(ctx context.Context, onWait func()) error {
		return tapes.Acquire(ctx, a.Leases, target.GetDevice(), onWait)
	}); err != nil {
		return nil, nil, err
	}
	stored, err := lookupTape(ctx, a, target)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := admit(target, stored)
	if err != nil {
		return nil, nil, err
	}
	return resolved, stored, a.checkSeries(ctx, resolved.Mode == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, stored)
}

// identifyTapeWrite identifies the cartridge the attempt holds, once, and rejects a different loaded
// Tape; FORMAT may find none, and APPEND requires one.
func identifyTapeWrite(ctx context.Context, a *Attempt, tapes *device.Tapes, target *entity.ArchiveMediaTarget) (*device.Identification, error) {
	identified, err := tapes.Identify(ctx, a.Leases, target.GetDevice(), a.Logger)
	if err != nil {
		return nil, err
	}
	return identified, checkTapeWriteIdentity(identified, target)
}

// logReadDirectoryPreparation reports the drive's read-directory preparation detail.
func logReadDirectoryPreparation(ctx context.Context, logger *logrus.Logger, devicePath string, started time.Time,
	report *entity.InspectDeviceResponse, message string,
) {
	for _, feature := range report.GetTape().GetFeatures() {
		if feature.Feature == entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_SOFTWARE_READ_ORDER {
			logger.WithContext(ctx).WithFields(map[string]any{
				"device": devicePath, "elapsed_ms": time.Since(started).Milliseconds(), "detail": feature.Detail,
			}).Info(message)
			return
		}
	}
}

// AdmitTapeWrite resolves what an LTFS and a tar write admit alike: the normalized barcode, and the
// FORMAT or APPEND eligibility against the registered record, which is nil for none. FORMAT requires an
// unregistered barcode; APPEND requires registered Tape Media, and a profile that names a format must
// name the registered one. The Backend then resolves the profile; a device inspection asks the same
// question without a lease.
func AdmitTapeWrite(target *entity.ArchiveMediaTarget, stored *Descriptor) (*entity.ArchiveMediaTarget, error) {
	resolved := proto.Clone(target).(*entity.ArchiveMediaTarget)
	barcode, err := entity.NormalizeTapeBarcode(resolved.Identity)
	if err != nil {
		return nil, err
	}
	resolved.Identity = barcode

	switch resolved.Mode {
	case entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT:
		if stored != nil {
			return nil, usertext.With(fmt.Errorf("Tape already exists in the Library; delete its Media metadata explicitly before formatting, barcode=%q", barcode), "This Tape is already in the Library. Select APPEND to add files. To erase the Tape, first remove its Media from the Library.")
		}
	case entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND:
		if stored == nil || stored.Profile.GetTape() == nil {
			return nil, usertext.With(fmt.Errorf("APPEND requires available registered Tape Media"), "This Tape is not in the Library. Select FORMAT, or first run a Media Scan of the Tape.")
		}
		if given := resolved.GetProfile().GetTape().FormatName(); given != "" && given != stored.Profile.GetTape().FormatName() {
			return nil, usertext.With(fmt.Errorf("APPEND format differs from the immutable Tape profile"), "APPEND uses the format that is on this Tape. Select that format.")
		}
	default:
		return nil, fmt.Errorf("Tape write mode is unsupported, mode=%s", resolved.Mode)
	}
	return resolved, nil
}

// newTapeName is the name a FORMAT gives its new Tape: the requested name, else the identification
// script's suggested name, else the barcode. identified's own identity does not stand in for the
// barcode: a FORMAT accepts a cartridge whose identification script reports no identity.
func newTapeName(name string, identified *device.Identification, barcode string) string {
	switch {
	case name != "":
		return name
	case identified.Name != "":
		return identified.Name
	default:
		return barcode
	}
}

// newTapeDescriptor is the Media a FORMAT creates for its resolved target: the format's profile with
// the type, serial number and label the cartridge reported, and its reported capacity. encryption is
// the retained key when it already exists.
func newTapeDescriptor(target *entity.ArchiveMediaTarget, identified *device.Identification, format *entity.TarFormat, encryption string) *Descriptor {
	return &Descriptor{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: target.GetIdentity(), Name: newTapeName(target.GetName(), identified, target.GetIdentity()),
		Profile:    identified.Describe(entity.NewTapeProfile(format, encryption)),
		CreateTime: time.Now(), CapacityBytes: identified.Capacity(),
	}
}

// unloadAfterFailure joins to err the unload of the matching cartridge after failed work that holds no
// raw descriptor.
func unloadAfterFailure(ctx context.Context, handle *device.Tape, err error) error {
	return errors.Join(err, handle.UnloadAfterFailure(ctx, err))
}

// preparedRead is the record of one Tape read Session: published once the Session is prepared, settled
// once its read order planning has finished.
type preparedRead struct {
	attempt *Attempt
	device  string
	value   *entity.TapePreparedRead
}

// newPreparedRead starts the record of a read of media with the requested order; coverage is its initial
// coverage detail.
func newPreparedRead(a *Attempt, device string, media *Descriptor, requested entity.TapeReadOrder, coverage string) *preparedRead {
	return &preparedRead{attempt: a, device: device, value: newTapePreparedRead(a.JobID, media, requested, coverage)}
}

// publish hands the record to the attempt's publication hook and logs the read order the Session
// prepared under message, with reason as the read order's reason.
func (p *preparedRead) publish(ctx context.Context, message, reason string) {
	p.attempt.PreparedRead(p.device, p.value)
	p.attempt.Logger.WithContext(ctx).WithFields(map[string]any{
		"device": p.device, "requested_read_order": p.value.RequestedOrder,
		"effective_read_order": p.value.EffectiveOrder, "read_order_reason": reason,
		"read_parameters_source": p.value.ParametersSource, "position_source": p.value.PositionSource,
	}).Info(message)
}

// planned settles the published record with the effective order and reason; a later Session's record
// for the same drive is left alone.
func (p *preparedRead) planned(order entity.TapeReadOrder, reason string) {
	p.attempt.PreparedReadPlanned(p.device, p.value.PreparedAtNs, order, reason)
}
