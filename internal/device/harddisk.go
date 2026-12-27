package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// HardDisk is a Hard disk leased for one attempt, with the Script group chosen for it. Every script
// of the group runs through it, with the environment and the leases a Volume's mount depends on.
type HardDisk struct {
	// group is the Script group whose scripts mount and format the disk.
	group ScriptGroup

	disks  *HardDisks
	leases *Leases
	logger *logrus.Logger

	// device is the by-id link the scripts are given; diskKey is the key the disk was leased under, and
	// identityKey the key of the identity it reports, which names its mount point.
	device      string
	diskKey     string
	identityKey string
	checked     disk.Disk

	identified *Identification
	mountPoint string
	// release gives the mount point back once the disk is unmounted.
	release func()
}

// Open takes the disk that Identify reported and chose a Script group for it: the group named, else the
// one recommended for the disk's type. FORMAT erases the disk, so it never falls back. The scripts'
// output goes to logger.
func (h *HardDisks) Open(leases *Leases, identified *Identification, device, group string, format bool, logger *logrus.Logger) (*HardDisk, error) {
	selected, err := selectGroup(h.scripts.Groups, group, identified.Type, format)
	if err != nil {
		return nil, err
	}
	return &HardDisk{
		group: selected, disks: h, leases: leases, logger: logger,
		device: device, diskKey: identified.DiskKey, checked: *identified.Disk, identified: identified, release: func() {},
	}, nil
}

// Identification is what the disk reports now: the one Identify made, then the one after a Format.
func (d *HardDisk) Identification() *Identification { return d.identified }

// HoldIdentity holds the lease of the identity the disk reports until the attempt ends; the same key
// guards a marker Volume of that identity. A disk without a filesystem has none. onWait observes an
// actual wait.
func (d *HardDisk) HoldIdentity(ctx context.Context, onWait func()) error {
	identity := d.identified.Identity
	if identity == "" {
		return nil
	}
	if err := d.leases.Acquire(ctx, VolumeKey(identity), onWait); err != nil {
		return err
	}
	d.identityKey = VolumeKey(identity)
	return nil
}

// Signatures lists, without changing anything, every signature on the disk and its partitions.
func (d *HardDisk) Signatures(ctx context.Context) ([]disk.Signature, error) {
	return d.disks.provider.Signatures(ctx, d.device)
}

// Format erases the disk with the group's format script, giving it a new filesystem named label, and
// identifies that filesystem. The script wipes the old signatures itself; the caller has already decided
// the disk may be erased. A format that left no filesystem reports an empty identity.
func (d *HardDisk) Format(ctx context.Context, label string) (*Identification, error) {
	// The disk is checked again right before it is erased: the link may have moved since it was listed.
	if err := checkDiskKey(d.device, d.diskKey); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, d.group.Format)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("MEDIA_NAME=%s", label))
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		return nil, usertext.With(fmt.Errorf("format Volume disk failed, device=%q, %w", d.device, err), "YATM cannot format this disk. Read the log for the output of the script.")
	}

	// The disk's new filesystem names the Volume.
	formatted, err := d.disks.identify(ctx, d.device, d.logger)
	if err != nil {
		return nil, err
	}
	d.identified = formatted
	return formatted, nil
}

// RecoverMount unmounts the leftover mount of an earlier run at this disk's own mount point. The caller
// holds the identity's lease, so no other attempt uses that point; a mount of a disk open in this
// process is no leftover. A disk mounted anywhere else is refused with where it is mounted. A disk that
// is not mounted elsewhere has nothing to recover.
func (d *HardDisk) RecoverMount(ctx context.Context) error {
	if d.checked.State != disk.MountedElsewhere {
		return nil
	}
	mounts := d.checked.MountPoints
	elsewhere := usertext.With(fmt.Errorf("Volume disk is mounted elsewhere, unmount it first, device=%q mounted_at=%q", d.device, strings.Join(mounts, ", ")), "This disk is mounted at %s. Unmount the disk. Then start again.", strings.Join(mounts, ", "))
	identity := d.identified.Identity
	if identity == "" || len(mounts) != 1 {
		return elsewhere
	}
	own, err := d.disks.mountPoint(identity)
	if err != nil {
		return err
	}
	if !samePath(mounts[0], own) {
		return elsewhere
	}
	if d.disks.mountOpen(own) {
		return usertext.With(fmt.Errorf("Volume disk is in use by an open session, device=%q mounted_at=%q", d.device, mounts[0]), "Another operation uses this disk. Wait until it ends. Then start again.")
	}

	// The recovery finishes even when the attempt is canceled meanwhile.
	d.logger.Warnf("unmount a leftover Volume mount, device=%q mount_point=%q", d.device, mounts[0])
	return d.unmount(context.WithoutCancel(ctx), mounts[0])
}

func samePath(a, b string) bool {
	if a == b {
		return true
	}
	resolved, err := filepath.EvalSymlinks(b)
	return err == nil && resolved == a
}

// Mount claims the disk's mount point, runs the group's mount script, trusting only its exit code, and
// returns the canonical directory the Volume's files are under, as the scripts may mount through a
// link. A failure leaves the disk unmounted, or retained as unavailable when it cannot be unmounted.
func (d *HardDisk) Mount(ctx context.Context) (_ string, returnErr error) {
	// Claim the mount point for this disk, then mount the disk that is still the leased one.
	mountPoint, err := d.disks.mountPoint(d.identified.Identity)
	if err != nil {
		return "", err
	}
	release, claimed := d.disks.claimMount(mountPoint)
	if !claimed {
		return "", fmt.Errorf("Volume mount point is in use by another open disk, mount_point=%q", mountPoint)
	}
	defer func() {
		if returnErr != nil {
			release()
		}
	}()
	if err := checkDiskKey(d.device, d.diskKey); err != nil {
		return "", err
	}

	// Create the empty directory the script mounts at, then run the mount script, and unmount after a
	// failure whatever state it left.
	if err := os.MkdirAll(mountPoint, 0o755); err != nil {
		return "", fmt.Errorf("create Volume mount point failed, %w", err)
	}
	cmd := exec.CommandContext(ctx, d.group.Mount)
	cmd.Env = append(cmd.Env,
		fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint), fmt.Sprintf("MEDIA_FORMAT=%s", d.identified.Format),
	)
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		return "", errors.Join(usertext.With(fmt.Errorf("mount Volume failed, device=%q, %w", d.device, err), "YATM cannot open the Volume on this disk. Read the log for the output of the script."), d.unmount(context.WithoutCancel(ctx), mountPoint))
	}
	d.logger.Infof("Volume mounted, device=%q mount_point=%q", d.device, mountPoint)
	d.mountPoint, d.release = mountPoint, release

	root, err := filepath.EvalSymlinks(mountPoint)
	if err != nil {
		return "", errors.Join(fmt.Errorf("resolve Volume mount point failed, mount_point=%q, %w", mountPoint, err), d.Unmount(context.WithoutCancel(ctx)))
	}
	return root, nil
}

// Unmount runs the group's unmount script and gives the mount point back. A failure retains the disk as
// unavailable until the service restarts; success removes the empty mount point.
func (d *HardDisk) Unmount(ctx context.Context) error {
	defer d.release()
	return d.unmount(ctx, d.mountPoint)
}

// unmount runs the unmount script, which succeeds when nothing is mounted.
func (d *HardDisk) unmount(ctx context.Context, mountPoint string) error {
	cmd := exec.CommandContext(ctx, d.group.Umount)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint))
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		d.keepUnavailable()
		return fmt.Errorf("unmount Volume failed, mount_point=%q, %w", mountPoint, err)
	}

	// Remove only the now-unmounted directory; failure is diagnostic.
	if err := os.Remove(mountPoint); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.logger.WithContext(ctx).WithError(err).Warnf("remove Volume mount point failed, mount_point=%q", mountPoint)
	}
	return nil
}

// keepUnavailable retains what the disk holds through settlement, since its mount state is unknown.
func (d *HardDisk) keepUnavailable() {
	const detail = "YATM could not release this disk after a failure. Check the disk. Then restart the service."
	d.leases.Retain(d.diskKey, detail)
	if d.identityKey != "" {
		d.leases.Retain(d.identityKey, detail)
	}
}
