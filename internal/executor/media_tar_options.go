package executor

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

type deviceSettingsKey struct{}

func (e *Executor) withDeviceSettings(ctx context.Context) (context.Context, error) {
	// Freeze Device settings at admission, before asynchronous work or a device wait.
	value, err := e.settings.Device.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Device Settings failed, %w", err)
	}
	return context.WithValue(ctx, deviceSettingsKey{}, proto.Clone(value).(*entity.DeviceSettings)), nil
}

func (e *Executor) deviceSettings(ctx context.Context) (*entity.DeviceSettings, error) {
	// Production uses its admitted snapshot, including automatic models, throughout the attempt.
	value, _ := ctx.Value(deviceSettingsKey{}).(*entity.DeviceSettings)
	if value == nil && e.settings != nil {
		var err error
		value, err = e.settings.Device.Current(ctx)
		if err != nil {
			return nil, fmt.Errorf("read Device Settings failed, %w", err)
		}
	}
	return value, nil
}

// checkTapeWriteShape checks a Tape write's values that need no device or record: a valid barcode, a
// Tape profile without a key, and for FORMAT the chosen format with both tar record fields.
func checkTapeWriteShape(target *entity.ArchiveMediaTarget) error {
	if _, err := entity.NormalizeTapeBarcode(target.Identity); err != nil {
		return usertext.With(err, "The barcode is not valid. Enter %d letters or digits.", entity.TapeBarcodeLength)
	}
	given := target.GetProfile().GetTape()
	if target.Profile != nil && given == nil {
		return fmt.Errorf("Tape write profile must be a Tape profile")
	}
	if given.GetEncryptionKey() != "" {
		return fmt.Errorf("Tape write takes no encryption key")
	}
	if target.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		return nil
	}
	switch given.FormatName() {
	case entity.TapeFormatLTFSV1:
		return nil
	case entity.TapeFormatTarPAXV1:
		return entity.ValidateTarProfile(given.GetTar())
	case "":
		return fmt.Errorf("FORMAT requires a Tape format")
	default:
		return fmt.Errorf("Tape write format is unsupported, format=%q", given.FormatName())
	}
}

// tarWriteDeviceDetail names a known physical blocker; optional diagnostic failures do not block a write.
// An unloaded cartridge does not either: inspection never loads one and the attempt does.
func tarWriteDeviceDetail(report *entity.InspectDeviceResponse) string {
	blocked := report.GetDevice().GetBusy() || report.GetTape().GetWriteProtected()
	switch report.GetReason() {
	case entity.DeviceReason_DEVICE_REASON_UNSPECIFIED, entity.DeviceReason_DEVICE_REASON_UNSUPPORTED,
		entity.DeviceReason_DEVICE_REASON_MALFORMED_RESPONSE, entity.DeviceReason_DEVICE_REASON_NOT_IMPLEMENTED,
		entity.DeviceReason_DEVICE_REASON_NO_MEDIUM, entity.DeviceReason_DEVICE_REASON_NOT_READY:
	default:
		blocked = true
	}
	if !blocked {
		return ""
	}
	return "Tape device is unavailable: " + report.GetDetail()
}

// CheckTarWrite answers a requested tar write with the admission of its attempt. The answer is advisory:
// the attempt repeats every check under its device lease.
func (e *Executor) CheckTarWrite(ctx context.Context, report *entity.InspectDeviceResponse, target *entity.ArchiveMediaTarget) {
	if target.GetKind() != entity.MediaKind_MEDIA_KIND_TAPE {
		report.WriteDetail = "device inspection checks only Tape writes"
		return
	}
	target, err := CheckWriteTarget(target)
	if err != nil {
		report.WriteDetail = usertext.Describe(err)
		return
	}
	if err := e.tapes.CheckConfigured(target.Device); err != nil {
		report.WriteDetail = usertext.Describe(err)
		return
	}
	barcode, err := entity.NormalizeTapeBarcode(target.Identity)
	if err != nil {
		report.WriteDetail = usertext.Describe(err)
		return
	}
	stored, err := e.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, barcode)
	if err != nil {
		report.WriteDetail = usertext.Describe(err)
		return
	}

	// The format of a write is the requested one for FORMAT and the registered one for APPEND. An
	// APPEND is first checked against its registered record, as its attempt does, so a missing or
	// differently formatted record is named before the format check below.
	format := target.GetProfile().GetTape().FormatName()
	if target.Mode == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND {
		if _, err := mediapkg.AdmitTapeWrite(target, descriptorOf(stored)); err != nil {
			report.WriteDetail = usertext.Describe(err)
			return
		}
		format = stored.Profile.GetTape().FormatName()
	}
	if format != "" && format != entity.TapeFormatTarPAXV1 {
		report.WriteDetail = fmt.Sprintf("device inspection checks only tar writes, format=%q", format)
		return
	}
	if _, err := mediapkg.AdmitTarWrite(target, descriptorOf(stored)); err != nil {
		report.WriteDetail = usertext.Describe(err)
		return
	}
	if detail := tarWriteDeviceDetail(report); detail != "" {
		report.WriteDetail = detail
		return
	}
	report.Writable = true
}
