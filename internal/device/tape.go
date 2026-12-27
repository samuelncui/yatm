package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// Tape is a Tape drive leased for one attempt. Raw access and every script of the drive run through it,
// with the lease the attempt took when it acquired the drive.
type Tape struct {
	tapes  *Tapes
	leases *Leases
	// logger receives the scripts' output and the warnings of Unmount and UnloadAfterFailure; it is never nil.
	logger *logrus.Logger
	device string
}

// Open takes the Tape drive the attempt holds. Nothing is acquired: leases are the attempt's, and Acquire
// has leased the drive. logger is the attempt's.
func (t *Tapes) Open(leases *Leases, device string, logger *logrus.Logger) *Tape {
	return &Tape{tapes: t, leases: leases, logger: logger, device: device}
}

// OpenRaw opens the leased drive for native access, which requires complete host ownership evidence. The
// cartridge is not moved.
func (t *Tape) OpenRaw(ctx context.Context) (*tape.Device, error) {
	return t.open(ctx, tape.NewDevice)
}

// LoadRaw opens the leased drive like OpenRaw after loading its cartridge, so tar work and Calibration pick up
// a cartridge an earlier step ejected, as the bundled identification script does.
func (t *Tape) LoadRaw(ctx context.Context) (*tape.Device, error) {
	return t.open(ctx, tape.LoadDevice)
}

func (t *Tape) open(ctx context.Context, open func(context.Context, tape.Identity, tape.Transport) (*tape.Device, error)) (*tape.Device, error) {
	// Raw access must use the configured identity captured by this active attempt's lease.
	if err := t.tapes.CheckConfigured(t.device); err != nil {
		return nil, err
	}
	resolved := t.leases.tapeResolved(t.device)
	if resolved == nil || !t.leases.Holds(resolved.key) {
		return nil, fmt.Errorf("raw Tape access requires the active attempt's device lease")
	}
	if resolved.err != nil {
		return nil, resolved.err
	}

	// Open only after complete host ownership evidence; construction owns transport cleanup.
	if err := t.tapes.provider.CheckOwnership(ctx, resolved.identity); err != nil {
		return nil, err
	}
	transport, err := t.tapes.provider.Open(resolved.identity)
	if err != nil {
		return nil, err
	}
	prepared, err := open(ctx, resolved.identity, transport)
	if errors.Is(err, tape.ErrUncertain) {
		t.keepUnavailable()
	}
	return prepared, err
}

// Close releases a descriptor that only looked or hands the drive to a Tape script; the cartridge stays
// loaded.
func (t *Tape) Close(ctx context.Context, prepared *tape.Device) error {
	return t.finish(ctx, prepared.Cleanup)
}

// Unload restores the descriptor's controls and then unloads the cartridge. A Media step unloads whether
// its work succeeded, failed or was cancelled, as the LTFS unmount does.
func (t *Tape) Unload(ctx context.Context, prepared *tape.Device) error {
	return t.finish(ctx, prepared.Finish)
}

func (t *Tape) finish(ctx context.Context, finish func(context.Context) error) error {
	// Cleanup is a mandatory gate, including controls changed before a Session could be returned.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	err := finish(cleanup)
	if err != nil {
		t.keepUnavailable()
	}
	return err
}

// UnloadAfterFailure ends failed work that holds no raw descriptor, as failed tar work ends: a briefly
// opened raw descriptor unloads the cartridge. It serves an LTFS Session that failed after its identity
// check but before its mount script ran, tar work whose Encrypt script failed while it held the drive,
// and a Calibration that failed between two descriptors. The scripts have exited (RunCmd waits for every
// holder of their output), and the raw open requires a clean holder check, so no script or LTFS process
// can own the drive. An LTFS mount failure instead runs the unmount adapter, because the script may have
// mounted LTFS. An uncertain outcome issues no motion. Without raw access the cartridge stays loaded, as
// the adapters alone leave it.
func (t *Tape) UnloadAfterFailure(ctx context.Context, cause error) error {
	if errors.Is(cause, tape.ErrUncertain) {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	prepared, err := t.OpenRaw(ctx)
	if err != nil {
		if errors.Is(err, tape.ErrUncertain) {
			return err
		}
		t.logger.WithContext(ctx).WithError(err).Warnf("failure leaves the cartridge loaded; native unload is unavailable, device=%q", t.device)
		return nil
	}
	return t.Unload(ctx, prepared)
}

// Drive returns the vendor and serial number of the leased drive as the kernel read them when it found the
// drive, each empty when unknown. It sends the drive nothing, so it can neither fail nor disturb a write.
func (t *Tape) Drive() (vendor, serial string) {
	resolved := t.leases.tapeResolved(t.device)
	if resolved == nil || resolved.err != nil {
		return "", ""
	}
	return resolved.identity.Drive()
}

// SupportsLTFS refuses LTFS FORMAT before any script or motion when the leased drive's passive report
// knows it supports no LTO-5 or later density. Unavailable raw facts leave support unknown.
func (t *Tape) SupportsLTFS(ctx context.Context) error {
	prepared, err := t.OpenRaw(ctx)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, tape.ErrUncertain) {
			return err
		}
		return nil
	}
	report := prepared.Report()
	if err := t.Close(ctx, prepared); err != nil {
		return err
	}
	if tape.LTFSUnsupported(report.GetTape().GetSupportedDensityCodes()) {
		return usertext.With(fmt.Errorf("Tape drive does not support LTFS (needs LTO-5 or later); use Tar, device=%q", t.device), "This drive does not support LTFS, which needs LTO-5 or later. Select the tar format.")
	}
	return nil
}

// identityEnv names the Tape for a script as MEDIA_IDENTITY and MEDIA_NAME, and as the TAPE_BARCODE and
// TAPE_NAME that v0.1.x scripts read. Only format and encrypt receive them.
func identityEnv(barcode, name string) []string {
	return []string{"MEDIA_IDENTITY=" + barcode, "MEDIA_NAME=" + name, "TAPE_BARCODE=" + barcode, "TAPE_NAME=" + name}
}

// workDirEnv gives a script the Tape's artifact directory as WORK_DIR, and as the TAPE_DIR that earlier
// v1 builds passed (v0.1.x never did).
func workDirEnv(tapeDir string) []string {
	return []string{"WORK_DIR=" + tapeDir, "TAPE_DIR=" + tapeDir}
}

// encryptCmd builds the Encrypt invocation without its work directory; the Encrypt script contract test
// checks its executable, arguments and working directory directly.
func (t *Tape) encryptCmd(ctx context.Context, keyPath, barcode, name string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.tapes.scripts.Encrypt)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", t.device), fmt.Sprintf("KEY_FILE=%s", keyPath))
	cmd.Env = append(cmd.Env, identityEnv(barcode, name)...)
	return cmd
}

// Encrypt runs the Encrypt script, which loads the key file into the drive.
func (t *Tape) Encrypt(ctx context.Context, keyPath, barcode, name, tapeDir string) error {
	cmd := t.encryptCmd(ctx, keyPath, barcode, name)
	cmd.Env = append(cmd.Env, workDirEnv(tapeDir)...)
	if err := tools.RunCmd(t.logger, cmd); err != nil {
		return usertext.With(fmt.Errorf("configure Tape encryption failed, %w", err), "YATM cannot set the encryption key in the drive. Read the log for the output of the script.")
	}
	return nil
}

// Format runs the format script, which makes an LTFS file system on the cartridge.
func (t *Tape) Format(ctx context.Context, barcode, name, tapeDir string) error {
	cmd := exec.CommandContext(ctx, t.tapes.scripts.Mkfs)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", t.device))
	cmd.Env = append(cmd.Env, identityEnv(barcode, name)...)
	cmd.Env = append(cmd.Env, workDirEnv(tapeDir)...)
	if err := tools.RunCmd(t.logger, cmd); err != nil {
		return usertext.With(fmt.Errorf("format Tape failed, %w", err), "YATM cannot format this Tape. Check its write-protect switch. Read the log for the output of the script.")
	}
	return nil
}

// Mount creates a temporary mount point and runs the Mount script, and returns the mount point. A failure
// runs the Unmount script, since the script may have mounted LTFS.
func (t *Tape) Mount(ctx context.Context, tapeDir string) (result string, returnErr error) {
	// A failed or canceled script can still have mounted LTFS; register physical cleanup first.
	mountPoint, err := os.MkdirTemp("", "yatm-ltfs-*")
	if err != nil {
		return "", fmt.Errorf("create Tape mount point failed, %w", err)
	}
	defer func() {
		if result == "" {
			returnErr = errors.Join(returnErr, t.Unmount(context.WithoutCancel(ctx), mountPoint, tapeDir))
		}
	}()

	// A successful mount transfers its directory and unmount obligation to the Session builder.
	cmd := exec.CommandContext(ctx, t.tapes.scripts.Mount)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", t.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint))
	cmd.Env = append(cmd.Env, workDirEnv(tapeDir)...)
	if err := tools.RunCmd(t.logger, cmd); err != nil {
		return "", usertext.With(fmt.Errorf("mount Tape failed, %w", err), "YATM cannot open this LTFS Tape. Read the log for the output of the script.")
	}
	return mountPoint, nil
}

// Unmount runs the Unmount script, the complete normal-unmount and physical-device release boundary, and
// removes the mount point. A failure retains the drive as unavailable until it is investigated.
func (t *Tape) Unmount(ctx context.Context, mountPoint, tapeDir string) error {
	cmd := exec.CommandContext(ctx, t.tapes.scripts.Umount)
	cmd.Env = append(cmd.Env, fmt.Sprintf("DEVICE=%s", t.device), fmt.Sprintf("MOUNT_POINT=%s", mountPoint))
	cmd.Env = append(cmd.Env, workDirEnv(tapeDir)...)
	if err := tools.RunCmd(t.logger, cmd); err != nil {
		t.keepUnavailable()
		return fmt.Errorf("unmount Tape failed, mount_point=%q, %w", mountPoint, err)
	}

	// Remove only the now-unmounted temporary directory; failure is diagnostic, not physical uncertainty.
	if err := os.Remove(mountPoint); err != nil {
		t.logger.WithContext(ctx).WithError(err).Warnf("remove Tape mount point failed, mount_point=%q", mountPoint)
	}
	return nil
}

// keepUnavailable retains a drive whose physical cleanup failed, so later attempts wait for an explicit
// investigation instead of reusing unknown device state. It uses the key the attempt leased, even when
// failed I/O makes sysfs unavailable.
func (t *Tape) keepUnavailable() {
	key := TapeKey(t.device)
	if resolved := t.leases.tapeResolved(t.device); resolved != nil {
		key = resolved.key
	}
	t.leases.Retain(key, "YATM could not release this device after a failure. Check the device. Then restart the service.")
}
