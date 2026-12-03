package executor

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
)

// InspectDevice performs bounded passive discovery of a configured Tape drive under a non-waiting
// lease and attaches the last prepared read of the device, which belongs to the flow that made it.
func (e *Executor) InspectDevice(ctx context.Context, device string) (*entity.InspectDeviceResponse, error) {
	result, err := e.tapes.InspectDevice(ctx, device)
	if result != nil {
		result.PreparedRead = e.lastPreparedRead(device)
	}
	return result, err
}

// InspectMedia identifies the Media loaded in a device without waiting for it, whatever its kind. A Volume
// also names the recommended Script group and lists the disk's signatures.
func (e *Executor) InspectMedia(ctx context.Context, kind entity.MediaKind, device string) (*devicepkg.Identification, string, []disk.Signature, error) {
	devices, err := e.devicesOf(kind)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%w: inspect Media kind is not supported, kind=%s", ErrInvalidRequest, kind)
	}
	inspection, err := devices.Inspect(ctx, device)
	if err != nil {
		return nil, "", nil, err
	}
	return inspection.Identification, inspection.ScriptGroup, inspection.Signatures, nil
}
