package settings

import (
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
)

// SelectTapeReadParameters chooses the Device's set for the loaded cartridge's recorded density,
// otherwise the built-in values. A set that names another drive serial does not apply; the returned
// reason then explains why the built-in values are used. Without a Tape report no set is available.
// The returned source is "configured", "builtin" or "unavailable".
func SelectTapeReadParameters(value *entity.DeviceSettings, device string, report *entity.InspectDeviceResponse,
) (*entity.TapeReadParameters, string, string) {
	if report.GetTape() == nil {
		return nil, "unavailable", "Drive applicability observations are unavailable"
	}
	reason := ""
	if density := report.GetTape().DensityCode; density != nil {
		for _, configured := range entity.TapeDefaults(value, device).GetReadParameters() {
			if configured.GetAppliesTo().GetDensityCode() != *density {
				continue
			}
			reason = tapeReadParametersReason(configured, report)
			if reason == "" {
				// Explicit parameters retain their presence and unknown values.
				return configured, "configured", ""
			}
			break
		}
	}
	return BuiltinTapeReadParametersFor(report.GetTape().DensityCode), "builtin", reason
}

// tapeReadParametersReason reports why a configured set for the loaded density does not apply to the
// inspected drive: it names another drive serial than the one the drive reports.
func tapeReadParametersReason(parameters *entity.TapeReadParameters, report *entity.InspectDeviceResponse) string {
	scope := parameters.GetAppliesTo()
	if scope.DriveSerial == nil || strings.TrimSpace(report.GetSerialNumber()) == scope.GetDriveSerial() {
		return ""
	}
	return fmt.Sprintf("Read parameters for density code %d apply to drive serial %q, not the reported %q; built-in values are used",
		scope.GetDensityCode(), scope.GetDriveSerial(), strings.TrimSpace(report.GetSerialNumber()))
}
