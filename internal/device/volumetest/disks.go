package volumetest

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/samuelncui/yatm/internal/device/disk"
)

// Disks is a disk.Provider over made-up disks with preset state, such as
// /dev/disk/by-id/ata-DEMO_HDD_0001.
type Disks []disk.Disk

var _ disk.Provider = Disks(nil)

func (d Disks) List(context.Context) ([]disk.Disk, error) {
	return append([]disk.Disk(nil), d...), nil
}

// Check finds the disk the device names, whichever link names it, as the machine's provider does.
func (d Disks) Check(_ context.Context, device string) (disk.Disk, error) {
	want := canonical(device)
	for _, candidate := range d {
		if candidate.Device == device || canonical(candidate.Device) == want {
			return candidate, nil
		}
	}
	return disk.Disk{}, fmt.Errorf("check %s failed, %w", device, disk.ErrNotFound)
}

// Signatures reports none: a made-up disk's old data is not modeled by default.
func (d Disks) Signatures(context.Context, string) ([]disk.Signature, error) { return nil, nil }

func canonical(device string) string {
	if resolved, err := filepath.EvalSymlinks(device); err == nil {
		return resolved
	}
	return device
}
