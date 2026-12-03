package executor

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
)

// devicesOf is the Devices of a Media kind: the one place that maps a kind to the device layer.
func (e *Executor) devicesOf(kind entity.MediaKind) (devicepkg.Devices, error) {
	switch kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		return e.tapes, nil
	case entity.MediaKind_MEDIA_KIND_DISC:
		return e.discs, nil
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		return e.disks, nil
	}
	return nil, fmt.Errorf("Media kind is unsupported, kind=%s", kind)
}

// CheckDeviceConfigured refuses, without hardware access, a device that its kind does not serve. A Hard
// disk is named by its by-id path and is checked under its lease when it is read.
func (e *Executor) CheckDeviceConfigured(kind entity.MediaKind, device string) error {
	devices, err := e.devicesOf(kind)
	if err != nil {
		return err
	}
	if err := devices.CheckConfigured(device); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return nil
}

// ListDevices reports every configured Tape drive, then every configured Disc device, without hardware access.
func (e *Executor) ListDevices() []*entity.DeviceSummary {
	var devices []*entity.DeviceSummary
	for _, listed := range []devicepkg.Devices{e.tapes, e.discs} {
		devices = append(devices, listed.List(context.Background())...)
	}
	return devices
}

// AcquireTapeDevice waits for a configured Tape drive and holds it until the Job attempt ends.
// Contention with another Client or operator request waits instead of failing the Job.
func (e *Executor) AcquireTapeDevice(ctx context.Context, jobID int64, device string, onWait func()) error {
	leases, err := e.attemptLeases(jobID)
	if err != nil {
		return err
	}
	return e.tapes.Acquire(ctx, leases, device, onWait)
}

// attemptLeases returns the leases of the Job's active attempt.
func (e *Executor) attemptLeases(jobID int64) (*devicepkg.Leases, error) {
	e.attemptsLock.Lock()
	defer e.attemptsLock.Unlock()
	current := e.attempts[jobID]
	if current == nil {
		return nil, fmt.Errorf("job attempt is not active, id=%d", jobID)
	}
	return current.leases, nil
}
