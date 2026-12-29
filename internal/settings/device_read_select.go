package settings

import "github.com/samuelncui/yatm/entity"

// SelectTapeReadParameters chooses the Device's set for the loaded cartridge's recorded density,
// otherwise the built-in values. Without a Tape report no set is available, and the last result says so.
// The returned source is "configured", "builtin" or "unavailable".
func SelectTapeReadParameters(value *entity.DeviceSettings, device string, report *entity.InspectDeviceResponse,
) (*entity.TapeReadParameters, string, string) {
	if report.GetTape() == nil {
		return nil, "unavailable", "Drive applicability observations are unavailable"
	}
	density := report.GetTape().DensityCode
	if density == nil {
		return BuiltinTapeReadParametersFor(nil), "builtin", ""
	}
	for _, configured := range entity.TapeDefaults(value, device).GetReadParameters() {
		if configured.GetAppliesTo().GetDensityCode() == *density {
			// Explicit parameters retain their presence and unknown values.
			return configured, "configured", ""
		}
	}
	return BuiltinTapeReadParametersFor(density), "builtin", ""
}
