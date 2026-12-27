package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// Disc is a Disc device leased for one attempt. Every script of the Disc devices runs through it, with
// the environment and the leases a Disc's mount, burn and release depend on.
type Disc struct {
	discs  *Discs
	leases *Leases
	logger *logrus.Logger

	device string
}

// Open takes the Disc device the attempt holds. The scripts' output goes to logger.
func (d *Discs) Open(leases *Leases, device string, logger *logrus.Logger) *Disc {
	return &Disc{discs: d, leases: leases, logger: logger, device: device}
}

// Identify identifies the disc in the device again, as after a burn.
func (d *Disc) Identify(ctx context.Context) (*Identification, error) {
	return d.discs.identify(ctx, d.device, d.logger)
}

// Mount creates a temporary mount point, runs the mount script, trusting only its exit code, and returns
// the mount point. A failure unmounts again, whatever state the script left.
func (d *Disc) Mount(ctx context.Context, fsType string) (result string, returnErr error) {
	// A failed or canceled script can still have mounted the disc; register cleanup first.
	mountPoint, err := os.MkdirTemp("", "yatm-disc-*")
	if err != nil {
		return "", fmt.Errorf("create Disc mount point failed, %w", err)
	}
	defer func() {
		if result == "" {
			returnErr = errors.Join(returnErr, d.Unmount(context.WithoutCancel(ctx), mountPoint))
		}
	}()

	// YATM trusts only the script's exit code.
	cmd := exec.CommandContext(ctx, d.discs.scripts.Mount)
	cmd.Env = append(cmd.Env,
		fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint),
		fmt.Sprintf("MEDIA_FORMAT=%s", fsType),
	)
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		return "", fmt.Errorf("mount Disc failed, %w", err)
	}
	return mountPoint, nil
}

// Unmount runs the unmount script, which succeeds when nothing is mounted, and removes the mount point.
// A failure retains the device as unavailable until it is investigated.
func (d *Disc) Unmount(ctx context.Context, mountPoint string) error {
	cmd := exec.CommandContext(ctx, d.discs.scripts.Umount)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint))
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		d.keepUnavailable()
		return fmt.Errorf("unmount Disc failed, mount_point=%q, %w", mountPoint, err)
	}

	// Remove only the now-unmounted temporary directory; failure is diagnostic.
	if err := os.Remove(mountPoint); err != nil {
		d.logger.WithContext(ctx).WithError(err).Warnf("remove Disc mount point failed, mount_point=%q", mountPoint)
	}
	return nil
}

// Release always runs the unmount script, so the drive is released like after a read.
func (d *Disc) Release(ctx context.Context) error {
	mountPoint, err := os.MkdirTemp("", "yatm-disc-*")
	if err != nil {
		return fmt.Errorf("create Disc mount point failed, %w", err)
	}
	return d.Unmount(ctx, mountPoint)
}

// Burn writes the path list of entries, in disc path order, into dir and runs the burn script with it,
// label as the volume label (MEDIA_NAME) and the filesystem UUID the burn at asks for (MEDIA_IDENTITY).
func (d *Disc) Burn(ctx context.Context, dir string, entries []disc.PathListEntry, label string, at time.Time) error {
	// The burn script reads the path list from the staging directory.
	list, err := writePathList(dir, entries)
	if err != nil {
		return err
	}

	// Run the burn script with the label and the UUID the burned disc is to report.
	_, uuid := disc.BurnUUID(at)
	cmd := exec.CommandContext(ctx, d.discs.scripts.Burn)
	cmd.Env = append(cmd.Env,
		fmt.Sprintf("DEVICE=%s", d.device), fmt.Sprintf("FILE_LIST=%s", list),
		fmt.Sprintf("MEDIA_NAME=%s", label), fmt.Sprintf("MEDIA_IDENTITY=%s", uuid),
	)
	if err := tools.RunCmd(d.logger, cmd); err != nil {
		return usertext.With(fmt.Errorf("burn Disc failed, device=%q, %w", d.device, err), "YATM cannot burn this Disc. Load another blank Disc. Read the log for the output of the script.")
	}
	return nil
}

// writePathList writes the burn's path list in disc path order into dir and returns its path.
func writePathList(dir string, entries []disc.PathListEntry) (string, error) {
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b disc.PathListEntry) int { return strings.Compare(a.DiscPath, b.DiscPath) })
	filename := filepath.Join(dir, "path-list")
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create Disc path list failed, %w", err)
	}
	err = disc.WritePathList(file, entries)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("write Disc path list failed, %w", err)
	}
	return filename, nil
}

// keepUnavailable retains the device through settlement, since its mount state is unknown.
func (d *Disc) keepUnavailable() {
	d.leases.Retain(discKey(d.device), "YATM could not release this device after a failure. Check the device. Then restart the service.")
}
