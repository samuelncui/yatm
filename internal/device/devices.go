package device

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/sirupsen/logrus"
)

// Devices are the configured devices of one Media kind. A flow lists them, inspects one without
// waiting, and leases and identifies one for an attempt; everything a user script does for the kind
// happens behind these calls.
type Devices interface {
	// List reports the devices without sending I/O to them.
	List(ctx context.Context) []*entity.DeviceSummary
	// CheckConfigured refuses, without hardware access, a device this kind does not serve. A Hard disk is
	// named by any of its by-id links and is checked under its lease when it is used, so every name passes.
	CheckConfigured(device string) error
	// Inspect leases a device without waiting, refuses one that is not usable, and identifies the medium in it.
	Inspect(ctx context.Context, device string) (*Inspection, error)
	// Acquire waits for the device and holds it in leases until they are released. onWait observes an actual
	// wait.
	Acquire(ctx context.Context, leases *Leases, device string, onWait func()) error
	// Identify identifies the medium in a device the attempt holds. logger receives the script's output; nil
	// logs to the standard logger.
	Identify(ctx context.Context, leases *Leases, device string, logger *logrus.Logger) (*Identification, error)
}

// Inspection is what Inspect learned about the medium in a device.
type Inspection struct {
	Identification *Identification
	// ScriptGroup names the Script group recommended for the medium's type, empty when none matches.
	ScriptGroup string
	// Signatures lists what a FORMAT would erase.
	Signatures []disk.Signature
}

// ErrInvalidInput marks a device input the caller must correct, such as an empty device name. The API
// edge reports it as invalid input, like the executor's ErrInvalidRequest.
var ErrInvalidInput = errors.New("invalid request")

// canonical resolves the links of a device path; a path that cannot be resolved keeps its spelling.
func canonical(device string) string {
	if resolved, err := filepath.EvalSymlinks(device); err == nil {
		return resolved
	}
	return device
}
