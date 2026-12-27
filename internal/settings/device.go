package settings

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/samuelncui/yatm/internal/usertext"
)

// DeviceGroup is the Device settings group. Saves and read-parameter replacements are serialized
// because every device's configuration lives in one document that a save replaces whole. The group
// strips the built-in read parameters before storing and attaches them to every value it returns.
type DeviceGroup struct {
	Group[*entity.DeviceSettings]
	lock sync.Mutex
}

// Save validates and replaces the Device settings.
func (g *DeviceGroup) Save(ctx context.Context, value *entity.DeviceSettings) (*entity.DeviceSettings, error) {
	g.lock.Lock()
	defer g.lock.Unlock()
	return g.Group.Save(ctx, value)
}

// ReplaceReadParameters replaces this device's set for the same density code, or adds it, keeping
// every other setting, through the group's ordinary validated save.
func (g *DeviceGroup) ReplaceReadParameters(ctx context.Context, device string, parameters *entity.TapeReadParameters) error {
	g.lock.Lock()
	defer g.lock.Unlock()
	value, err := g.Group.Current(ctx)
	if err != nil {
		return err
	}
	var tapeSettings *entity.TapeDeviceSettings
	for _, config := range value.Devices {
		if config.Device == device && config.GetTape() != nil {
			tapeSettings = config.GetTape()
			break
		}
	}
	if tapeSettings == nil {
		tapeSettings = &entity.TapeDeviceSettings{}
		value.Devices = append(value.Devices, &entity.DeviceConfig{Device: device, Options: &entity.DeviceConfig_Tape{Tape: tapeSettings}})
	}
	density := parameters.GetAppliesTo().GetDensityCode()
	replaced := false
	for index, existing := range tapeSettings.ReadParameters {
		if existing.GetAppliesTo().GetDensityCode() == density {
			tapeSettings.ReadParameters[index], replaced = parameters, true
			break
		}
	}
	if !replaced {
		tapeSettings.ReadParameters = append(tapeSettings.ReadParameters, parameters)
	}
	_, err = g.Group.Save(ctx, value)
	return err
}

// ValidateDevice validates saved Device settings, including currently inactive configured entries.
func ValidateDevice(value *entity.DeviceSettings) error {
	// Stored keys retain deployment spelling and never grant access to a device.
	seen := make(map[string]bool, len(value.GetDevices()))
	for _, config := range value.GetDevices() {
		key := config.GetDevice()
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("Device entry is blank")
		}
		if seen[key] {
			return usertext.With(fmt.Errorf("Device entry is duplicated, device=%q", key), "The Settings list the device %q twice. Keep one entry.", key)
		}
		seen[key] = true
		if config.GetDisc() != nil {
			continue
		}
		tape := config.GetTape()
		if tape == nil {
			return fmt.Errorf("Device settings are missing, device=%q", key)
		}
		if tape.DefaultFormat != nil && tape.GetDefaultFormat() != entity.TapeFormatLTFSV1 && tape.GetDefaultFormat() != entity.TapeFormatTarPAXV1 {
			return usertext.With(fmt.Errorf("Device default format is unsupported, device=%q", key), "Default Tape format is not supported. Select LTFS or tar.")
		}
		if tape.GetReadOrder() != entity.TapeReadOrder_TAPE_READ_ORDER_UNSPECIFIED && tape.GetReadOrder() != entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL && tape.GetReadOrder() != entity.TapeReadOrder_TAPE_READ_ORDER_AUTO {
			return usertext.With(fmt.Errorf("Device Tape read order must be LOGICAL or AUTO, device=%q", key), "Read order is not supported. Select LOGICAL or AUTO.")
		}
		if seconds := tape.GetCapacityPollIntervalSeconds(); seconds > 0 && seconds < MinCapacityPollSeconds {
			return usertext.With(fmt.Errorf("Device capacity polling interval must be zero or at least %d seconds, device=%q", MinCapacityPollSeconds, key), "Tar capacity polling interval (seconds) is too small. Set 0, or %d or more.", MinCapacityPollSeconds)
		}
		if tape.ReadPlanningSeconds != nil && tape.GetReadPlanningSeconds() == 0 {
			return usertext.With(fmt.Errorf("Device read planning seconds must be positive, device=%q", key), "Read planning budget (seconds) must be more than 0. Enter a larger value, or clear the field.")
		}
		if err := ValidateCompressionOptions(tape.Compression); err != nil {
			return fmt.Errorf("Device compression is invalid, device=%q, %w", key, err)
		}
		if err := entity.ValidateTarFormat(tape.TarFormat); err != nil {
			return fmt.Errorf("Device tar options are invalid, device=%q, %w", key, err)
		}
		densities := make(map[uint32]bool, len(tape.ReadParameters))
		for _, parameters := range tape.ReadParameters {
			if err := ValidateTapeReadParameters(parameters); err != nil {
				return usertext.With(fmt.Errorf("Device read parameters are invalid, device=%q, %w", key, err), "A read parameter of the device %q is not valid. Correct the field in Details.", key)
			}
			density := parameters.GetAppliesTo().GetDensityCode()
			if densities[density] {
				return usertext.With(fmt.Errorf("Device read parameters repeat density code %d, device=%q", density, key), "The device %q has two sets of read parameters for one density code. Remove one.", key)
			}
			densities[density] = true
		}
	}
	return nil
}

// ValidateTapeReadParameters checks one parameter set: it must name its density code, and supplied
// measurements must be usable. Missing measurements stay unknown; completeness belongs to the
// prepared read session, independently for each method.
func ValidateTapeReadParameters(value *entity.TapeReadParameters) error {
	if value == nil {
		return fmt.Errorf("read parameters are empty")
	}
	scope := value.AppliesTo
	if scope == nil || scope.DensityCode == nil {
		return fmt.Errorf("read parameters density_code is required")
	}
	if scope.GetDensityCode() > 255 {
		return fmt.Errorf("read parameters density_code must be between 0 and 255")
	}
	if scope.DriveSerial != nil && strings.TrimSpace(scope.GetDriveSerial()) == "" {
		return fmt.Errorf("read parameters drive_serial must be nonempty when supplied")
	}

	if geometry := value.Geometry; geometry != nil && geometry.NominalWraps != nil && geometry.GetNominalWraps() == 0 {
		return fmt.Errorf("read parameters nominal_wraps must be positive")
	}

	// Positioning terms and additional READ time cannot be negative.
	if positioning := value.Positioning; positioning != nil {
		for _, field := range []struct {
			name  string
			value *float64
		}{
			{"base_seconds", positioning.BaseSeconds},
			{"approach_reversal_seconds", positioning.ApproachReversalSeconds},
			{"seek_seconds_per_wrap", positioning.SeekSecondsPerWrap},
		} {
			if err := validateReadSeconds(field.name, field.value); err != nil {
				return err
			}
		}
	}
	if reading := value.Reading; reading != nil {
		if rate := reading.BytesPerSecond; rate != nil && (math.IsNaN(*rate) || math.IsInf(*rate, 0) || *rate <= 0) {
			return fmt.Errorf("read parameters bytes_per_second must be finite and positive")
		}
		if err := validateReadSeconds("filemark_overhead_seconds", reading.FilemarkOverheadSeconds); err != nil {
			return err
		}
	}
	if completion := value.Completion; completion != nil {
		if completion.FullSpanSeconds != nil && completion.GetFullSpanSeconds() <= 0 {
			return fmt.Errorf("read parameters full_span_seconds must be positive")
		}
		for _, field := range []struct {
			name  string
			value *float64
		}{
			{"completion.full_span_seconds", completion.FullSpanSeconds},
			{"completion.fixed_seconds", completion.FixedSeconds},
			{"completion.ltfs_unmount_seconds", completion.LtfsUnmountSeconds},
		} {
			if err := validateReadSeconds(field.name, field.value); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateReadSeconds(name string, value *float64) error {
	if value == nil {
		return nil
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) || math.Abs(*value) >= float64(math.MaxInt64)/float64(time.Second) {
		return fmt.Errorf("read parameters %s must be finite and representable as a duration", name)
	}
	if *value < 0 {
		return fmt.Errorf("read parameters %s must be nonnegative", name)
	}
	return nil
}

// TapeDefaultReadOrder resolves the logical baseline for an unset preference.
func TapeDefaultReadOrder(value *entity.TapeDeviceSettings) entity.TapeReadOrder {
	if value.GetReadOrder() == entity.TapeReadOrder_TAPE_READ_ORDER_UNSPECIFIED {
		return entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL
	}
	return value.GetReadOrder()
}

const (
	// MinCapacityPollSeconds is the shortest capacity polling interval; zero turns polling off.
	MinCapacityPollSeconds = 5
	// DefaultCapacityPollInterval is the cadence of a device that sets none.
	DefaultCapacityPollInterval = 5 * time.Second
)

// TapeCapacityPollInterval resolves the default cadence while preserving an explicit Off.
func TapeCapacityPollInterval(value *entity.TapeDeviceSettings) time.Duration {
	if value == nil || value.CapacityPollIntervalSeconds == nil {
		return DefaultCapacityPollInterval
	}
	return time.Duration(value.GetCapacityPollIntervalSeconds()) * time.Second
}

// TapeReadPlanningBudget resolves the attempt's frozen whole-Tape planning allowance.
func TapeReadPlanningBudget(value *entity.TapeDeviceSettings) time.Duration {
	if value == nil || value.ReadPlanningSeconds == nil {
		return readplan.DefaultBudget
	}
	return time.Duration(value.GetReadPlanningSeconds()) * time.Second
}
