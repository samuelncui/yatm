package device

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

var _ Devices = (*HardDisks)(nil)

// HardDisks are the Hard disks a Volume can live on. They are listed from the kernel's state, leased
// by their canonical disk, identified by the Info script and mounted by a Script group's scripts.
type HardDisks struct {
	queue    *Queue
	scripts  HardDiskScripts
	work     string
	provider disk.Provider

	// mountsLock protects mounts, the mount points of the open Hard disks.
	mountsLock sync.Mutex
	mounts     map[string]struct{}
}

// NewHardDisks serves the Hard disks of the machine, leasing them in queue. work is the directory the
// mount points and the scripts' output files are made under.
func NewHardDisks(queue *Queue, scripts HardDiskScripts, work string) *HardDisks {
	return &HardDisks{queue: queue, scripts: scripts, work: work, provider: disk.New(), mounts: make(map[string]struct{})}
}

// UseProvider replaces the provider of the Hard disks, which defaults to the machine's own. Tests and
// the Demo use it to offer made-up disks. Call it before the Hard disks serve.
func (h *HardDisks) UseProvider(provider disk.Provider) { h.provider = provider }

// hardDiskKey leases a Hard disk by its canonical disk, so two by-id links of one disk share a lease.
func hardDiskKey(device string) string {
	return VolumeKey(canonical(device))
}

// List reports the Hard disks a Volume can live on, in the provider's order. It lists none when no
// Script group is configured, or when the disks cannot be listed (logged as a warning, so the other
// listings stay available). The listing sends no I/O to a disk.
func (h *HardDisks) List(ctx context.Context) []*entity.DeviceSummary {
	if len(h.scripts.Groups) == 0 {
		return nil
	}
	disks, err := h.provider.List(ctx)
	if err != nil {
		logrus.WithError(err).Warn("list Hard disks failed")
		return nil
	}
	summaries := make([]*entity.DeviceSummary, 0, len(disks))
	for _, listed := range disks {
		key := hardDiskKey(listed.Device)
		summary := &entity.DeviceSummary{
			Device:        listed.Device,
			Kind:          entity.DeviceKind_DEVICE_KIND_VOLUME,
			Busy:          h.queue.Held(key),
			Detail:        listed.Detail,
			State:         deviceState(listed.State),
			CapacityBytes: int64(listed.CapacityBytes),
		}
		if summary.Busy {
			// A retained disk says why, as a Tape or Disc device does.
			if reason := h.queue.Unavailable(key); reason != "" {
				summary.Detail = reason
			}
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

func deviceState(state disk.State) entity.DeviceState {
	switch state {
	case disk.Usable:
		return entity.DeviceState_DEVICE_STATE_USABLE
	case disk.MountedElsewhere:
		return entity.DeviceState_DEVICE_STATE_MOUNTED_ELSEWHERE
	case disk.Claimed:
		return entity.DeviceState_DEVICE_STATE_CLAIMED
	}
	return entity.DeviceState_DEVICE_STATE_UNSPECIFIED
}

// CheckConfigured accepts every name: a Hard disk is checked under its lease when it is used.
func (h *HardDisks) CheckConfigured(string) error { return nil }

// ScriptGroups reports the configured Script groups in configuration order.
func (h *HardDisks) ScriptGroups() []*entity.ScriptGroup {
	groups := make([]*entity.ScriptGroup, 0, len(h.scripts.Groups))
	for _, group := range h.scripts.Groups {
		groups = append(groups, &entity.ScriptGroup{Name: group.Name, Types: append([]string(nil), group.Types...), CanFormat: group.Format != ""})
	}
	return groups
}

// Inspect identifies the medium in a Hard disk, given any of its /dev/disk/by-id links, without mounting
// it, and names the Script group recommended for its type. It takes the disk's lease without waiting and
// refuses a disk that is not usable.
func (h *HardDisks) Inspect(ctx context.Context, device string) (*Inspection, error) {
	if device == "" {
		return nil, fmt.Errorf("%w: inspect Volume device is empty", ErrInvalidInput)
	}
	if len(h.scripts.Groups) == 0 {
		return nil, errNoScriptGroup
	}

	// Resolve the link once: the lease and the check below name the same disk.
	key := hardDiskKey(device)
	release, acquired := h.queue.TryAcquire(key)
	if !acquired {
		return nil, usertext.With(fmt.Errorf("inspect Volume disk is busy, device=%q", device), "Another operation uses this disk. Wait until it ends. Then start again.")
	}
	defer release()

	// Check the disk under its lease, the same way a Job does right before use.
	checked, err := h.provider.Check(ctx, device)
	if err != nil {
		return nil, fmt.Errorf("check Volume disk failed, device=%q, %w", device, err)
	}
	if err := checkDiskKey(device, key); err != nil {
		return nil, err
	}
	if checked.State != disk.Usable {
		return nil, usertext.With(fmt.Errorf("Volume disk is not usable, device=%q, %s", device, checked.Detail), "Another program or a storage pool possibly uses this disk. Select a different disk, or release this one.")
	}

	identified, err := h.identify(ctx, device, nil)
	if err != nil {
		return nil, fmt.Errorf("inspect Volume failed, %w", err)
	}
	inspection := &Inspection{Identification: identified}
	if index := recommendedGroup(h.scripts.Groups, identified.Type); index >= 0 {
		inspection.ScriptGroup = h.scripts.Groups[index].Name
	}

	// Report what a FORMAT would erase, still under the lease.
	inspection.Signatures, err = h.provider.Signatures(ctx, device)
	if err != nil {
		return nil, fmt.Errorf("list the disk's signatures failed, device=%q, %w", device, err)
	}
	return inspection, nil
}

// Acquire waits for a Hard disk, given any of its /dev/disk/by-id links, and holds it until the leases
// are released.
func (h *HardDisks) Acquire(ctx context.Context, leases *Leases, device string, onWait func()) error {
	if len(h.scripts.Groups) == 0 {
		return errNoScriptGroup
	}
	return leases.Acquire(ctx, hardDiskKey(device), onWait)
}

// Identify is the step after Acquire, as the Tape and Disc identification is theirs: under the lease it
// checks the disk right before use, once (still attached, not claimed and, for a disk that looks usable,
// opened exclusively), refuses one that cannot be used, and identifies it once. The result carries the
// check, which the attempt's Hard disk mounts from.
func (h *HardDisks) Identify(ctx context.Context, leases *Leases, device string, logger *logrus.Logger) (*Identification, error) {
	checked, err := h.provider.Check(ctx, device)
	if err != nil {
		return nil, fmt.Errorf("check Volume disk failed, device=%q, %w", device, err)
	}

	// The link may have moved to another disk while the lease was waited for; that disk is not leased.
	key := hardDiskKey(device)
	if !leases.Holds(key) {
		return nil, fmt.Errorf("the disk link no longer resolves to the leased disk, device=%q now=%q", device, key)
	}
	if checked.State != disk.Usable && checked.State != disk.MountedElsewhere {
		if checked.Detail == "" {
			checked.Detail = "its state is unknown"
		}
		return nil, usertext.With(fmt.Errorf("Volume disk is not available, device=%q, %s", device, checked.Detail), "Another program or a storage pool possibly uses this disk. Select a different disk, or release this one.")
	}
	identified, err := h.identify(ctx, device, logger)
	if err != nil {
		return nil, err
	}
	identified.Disk, identified.DiskKey = &checked, key
	return identified, nil
}

// identify runs the Info script. A Volume's identity is its filesystem UUID, empty when the disk has no
// filesystem. It names the Volume's mount directory, and the format tells the mount script which
// filesystem to mount.
func (h *HardDisks) identify(ctx context.Context, device string, logger *logrus.Logger) (*Identification, error) {
	if h.scripts.Info == "" {
		return nil, usertext.With(fmt.Errorf("the Volume information script is not configured (scripts.volume.info); it identifies every Volume disk"), "No Volume information script is configured. Set scripts.volume.info. Then restart the service.")
	}
	report, err := runIdentification(ctx, logger, h.work, h.scripts.Info, "Volume", device)
	if err != nil {
		return nil, err
	}
	if report.Identity == nil {
		return nil, fmt.Errorf("read Volume info failed: missing identity field, device=%q", device)
	}
	identity := strings.TrimSpace(*report.Identity)
	if identity != "" {
		if err := entity.ValidateVolumeIdentity(identity); err != nil {
			return nil, fmt.Errorf("read Volume info failed: invalid identity, device=%q, %w", device, err)
		}
		if report.Format == "" {
			return nil, fmt.Errorf("read Volume info failed: a Volume with an identity needs a format, device=%q", device)
		}
	}
	return report.Identification(identity), nil
}

// checkDiskKey refuses when the link no longer resolves to the leased disk, which the lease then does not
// protect.
func checkDiskKey(device, leased string) error {
	if now := hardDiskKey(device); now != leased {
		return usertext.With(fmt.Errorf("the disk link no longer resolves to the leased disk, device=%q leased=%q now=%q", device, leased, now), "The disk changed during the operation. Check the disk. Then start again.")
	}
	return nil
}

// mountPoint is where a Volume with this identity is mounted, as an absolute path whatever the work
// directory is: the mount table, the scripts and the Volume root all need one.
func (h *HardDisks) mountPoint(identity string) (string, error) {
	work, err := filepath.Abs(h.work)
	if err != nil {
		return "", fmt.Errorf("resolve the work directory failed, %w", err)
	}
	return filepath.Join(work, "volumes", identity), nil
}

// claimMount records a mount point an open Hard disk uses, and reports false when another open Hard
// disk already uses it. The release is safe to call twice.
func (h *HardDisks) claimMount(point string) (func(), bool) {
	h.mountsLock.Lock()
	defer h.mountsLock.Unlock()
	if _, used := h.mounts[point]; used {
		return nil, false
	}
	h.mounts[point] = struct{}{}
	return sync.OnceFunc(func() {
		h.mountsLock.Lock()
		delete(h.mounts, point)
		h.mountsLock.Unlock()
	}), true
}

func (h *HardDisks) mountOpen(point string) bool {
	h.mountsLock.Lock()
	defer h.mountsLock.Unlock()
	_, used := h.mounts[point]
	return used
}
