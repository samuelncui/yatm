package device

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

var _ Devices = (*Tapes)(nil)

// TapeScripts are the user-owned scripts that identify, encrypt, format, mount and unmount a Tape.
// ReadInfo identifies every LTFS and tar Tape; the others serve LTFS, and tar runs Encrypt.
type TapeScripts struct {
	Encrypt  string
	Mkfs     string
	Mount    string
	Umount   string
	ReadInfo string
}

// TapeProvider owns passive OS resolution, ownership evidence and raw observations.
type TapeProvider interface {
	Resolve(string) (tape.Identity, error)
	CheckOwnership(context.Context, tape.Identity) error
	Inspect(context.Context, tape.Identity) (*entity.InspectDeviceResponse, error)
	Open(tape.Identity) (tape.Transport, error)
}

type rawTapeProvider struct{}

func (rawTapeProvider) Resolve(device string) (tape.Identity, error) { return tape.Resolve(device) }

func (rawTapeProvider) CheckOwnership(ctx context.Context, identity tape.Identity) error {
	return tape.CheckOwnership(ctx, identity)
}

func (rawTapeProvider) Inspect(ctx context.Context, identity tape.Identity) (*entity.InspectDeviceResponse, error) {
	return tape.Inspect(ctx, identity)
}

func (rawTapeProvider) Open(identity tape.Identity) (tape.Transport, error) {
	return tape.OpenTransport(identity.SG, false)
}

// tapeResolution is what a configured Tape name resolved to: its identity, the lease key and the
// resolution error that blocks raw access.
type tapeResolution struct {
	identity tape.Identity
	key      string
	err      error
}

// Tapes are the configured Tape drives, which serve LTFS and tar alike. They are resolved to one
// physical drive across the configured aliases, leased by that identity, identified by the
// identification script and observed passively without a lease the attempt holds.
type Tapes struct {
	queue    *Queue
	devices  []string
	scripts  TapeScripts
	work     string
	provider TapeProvider

	// lock keeps identity capture and non-waiting admission together. No callback runs under it.
	lock sync.Mutex
}

// NewTapes serves the configured Tape drives, leasing them in queue. work is the directory the
// identification script's output files and the key files are made under.
func NewTapes(queue *Queue, devices []string, scripts TapeScripts, work string) *Tapes {
	return &Tapes{queue: queue, devices: devices, scripts: scripts, work: work, provider: rawTapeProvider{}}
}

// UseProvider replaces the provider of the Tape drives, which defaults to the machine's own. Tests use
// it to offer made-up drives. Call it before the Tapes serve.
func (t *Tapes) UseProvider(provider TapeProvider) { t.provider = provider }

// CheckConfigured refuses a device that is not one of the configured Tape drives, by its configured
// spelling.
func (t *Tapes) CheckConfigured(device string) error {
	if slices.Contains(t.devices, device) {
		return nil
	}
	return usertext.With(fmt.Errorf("Tape device is not configured, device=%q", device), "This Tape drive is not in the configuration file. Select a configured drive.")
}

// resolveLocked requires lock. It resolves only configured names, including udev symlinks, before any
// lease or raw command; a caller that takes a lease without waiting keeps the lock until the key is
// taken. A name without a resolved identity leases under its configured spelling.
func (t *Tapes) resolveLocked() map[string]*tapeResolution {
	resolved := make(map[string]*tapeResolution, len(t.devices))
	for _, device := range t.devices {
		identity, err := t.provider.Resolve(device)
		key := TapeKey(device)
		if identity.Key != "" {
			key = TapeKey(identity.Key)
		}
		resolved[device] = &tapeResolution{identity: identity, key: key, err: err}
	}
	return resolved
}

// tryAcquire keeps identity capture and non-waiting admission under the same lock.
func (t *Tapes) tryAcquire(device string) (*tapeResolution, func(), bool) {
	t.lock.Lock()
	defer t.lock.Unlock()
	resolved := t.resolveLocked()[device]
	release, acquired := t.queue.TryAcquire(resolved.key)
	return resolved, release, acquired
}

// attemptResolution is the resolution the attempt received when it first used a configured name; every
// later lease of the attempt keeps that key.
func (t *Tapes) attemptResolution(leases *Leases, device string) *tapeResolution {
	t.lock.Lock()
	defer t.lock.Unlock()
	leases.lock.Lock()
	defer leases.lock.Unlock()
	resolved := leases.tapes[device]
	if resolved == nil {
		resolved = t.resolveLocked()[device]
		if leases.tapes == nil {
			leases.tapes = make(map[string]*tapeResolution)
		}
		leases.tapes[device] = resolved
	}
	return resolved
}

func (t *Tapes) summary(device, key string) *entity.DeviceSummary {
	summary := &entity.DeviceSummary{Device: device, Kind: entity.DeviceKind_DEVICE_KIND_TAPE, Busy: t.queue.Held(key)}
	if summary.Busy {
		summary.Detail = t.queue.Unavailable(key)
		if summary.Detail == "" {
			summary.Detail = "Tape device is in use"
		}
	}
	return summary
}

// List reports the configured Tape drives ordered by configured name, without hardware access. The
// configured spelling remains the operator-facing identifier across aliases.
func (t *Tapes) List(context.Context) []*entity.DeviceSummary {
	t.lock.Lock()
	resolved := t.resolveLocked()
	t.lock.Unlock()
	summaries := make([]*entity.DeviceSummary, 0, len(t.devices))
	for _, device := range t.devices {
		summaries = append(summaries, t.summary(device, resolved[device].key))
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Device < summaries[j].Device })
	return summaries
}

// TryAcquire reserves a configured drive without waiting and captures its release key.
func (t *Tapes) TryAcquire(device string) (func(), bool, error) {
	// Reject names outside the configured Tape adapter boundary.
	if err := t.CheckConfigured(device); err != nil {
		return nil, false, err
	}

	// A raw-inspection failure does not prevent configured LTFS adapters from taking their lease.
	_, release, acquired := t.tryAcquire(device)
	return release, acquired, nil
}

// Acquire waits for a configured Tape drive and holds it until the leases are released. Contention
// with another Client or operator request waits instead of failing the Job.
func (t *Tapes) Acquire(ctx context.Context, leases *Leases, device string, onWait func()) error {
	// An unknown drive is a configuration error, not contention to wait for.
	if err := t.CheckConfigured(device); err != nil {
		return err
	}

	// The attempt resolves each configured name once and keeps that key for every later lease.
	return leases.Acquire(ctx, t.attemptResolution(leases, device).key, onWait)
}

// Inspect identifies the Tape in a configured drive without waiting for it, holding the drive's lease
// only while it identifies.
func (t *Tapes) Inspect(ctx context.Context, device string) (*Inspection, error) {
	if device == "" {
		return nil, fmt.Errorf("%w: inspect Tape device is empty", ErrInvalidInput)
	}

	// Invoke the configured identity adapter only while holding the device lease.
	release, acquired, err := t.TryAcquire(device)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, usertext.With(fmt.Errorf("inspect Tape device is busy, device=%q", device), "Another operation uses this drive. Wait until it ends. Then start again.")
	}
	defer release()

	identified, err := t.identify(ctx, device, nil)
	if err != nil {
		return nil, fmt.Errorf("inspect Tape identity failed, %w", err)
	}
	return &Inspection{Identification: identified}, nil
}

// Identify runs the identification script in a drive the attempt holds and reports the Tape. An empty
// identity means nothing identifiable is there (an unassigned Tape).
func (t *Tapes) Identify(ctx context.Context, _ *Leases, device string, logger *logrus.Logger) (*Identification, error) {
	return t.identify(ctx, device, logger)
}

func (t *Tapes) identify(ctx context.Context, device string, logger *logrus.Logger) (*Identification, error) {
	if t.scripts.ReadInfo == "" {
		return nil, usertext.With(fmt.Errorf("the Tape device-information script is not configured (scripts.tape.info); it identifies every LTFS and tar Tape"), "No Tape information script is configured. Set scripts.tape.info. Then restart the service.")
	}
	report, err := runIdentification(ctx, logger, t.work, t.scripts.ReadInfo, "tape", device)
	if err != nil {
		return nil, err
	}

	// The historical `barcode` key is a Tape's identity when the script reports no `identity`.
	reported := report.Identity
	if reported == nil {
		reported = report.Barcode
	}
	if reported == nil {
		return nil, fmt.Errorf("read tape info failed: missing identity or barcode field")
	}
	identity, err := normalizeReportedTapeBarcode(*reported)
	if err != nil {
		return nil, err
	}
	return report.Identification(identity), nil
}

// normalizeReportedTapeBarcode keeps reported cartridge labels separate from strict operator-supplied targets.
func normalizeReportedTapeBarcode(value string) (string, error) {
	// Historical probes and MAM can include the media suffix after the six-character identity.
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > 6 {
		value = value[:6]
	}
	barcode, err := entity.NormalizeTapeBarcode(value)
	if err != nil {
		return "", fmt.Errorf("invalid tape barcode, %w", err)
	}
	return barcode, nil
}

// InspectDevice performs bounded passive discovery of a configured drive under a non-waiting lease.
// A leased Media session uses the same provider directly without reacquiring its resource.
func (t *Tapes) InspectDevice(ctx context.Context, device string) (*entity.InspectDeviceResponse, error) {
	// An arbitrary path never reaches a provider, and already-canceled requests take no lease.
	if err := t.CheckConfigured(device); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, release, acquired := t.tryAcquire(device)
	identity, key, resolveErr := resolved.identity, resolved.key, resolved.err
	reply := &entity.InspectDeviceResponse{Device: &entity.DeviceSummary{Device: device, Kind: entity.DeviceKind_DEVICE_KIND_TAPE}}
	if !acquired {
		reply.Device = t.summary(device, key)
		reply.Device.Busy = true
		if reply.Device.Detail == "" {
			reply.Device.Detail = "Tape device is in use"
		}
		reply.Reason, reply.Detail = entity.DeviceReason_DEVICE_REASON_BUSY, reply.Device.Detail
		return reply, nil
	}
	retain := false
	defer func() {
		if !retain {
			release()
		}
	}()

	// Lack of raw access facts blocks inspection without changing existing LTFS admission.
	if resolveErr != nil {
		reply.Reason, reply.Detail = tape.Reason(resolveErr), resolveErr.Error()
		if reply.Reason == entity.DeviceReason_DEVICE_REASON_TRANSPORT_ERROR {
			reply.Reason = entity.DeviceReason_DEVICE_REASON_TRANSPORT_UNAVAILABLE
		}
		return reply, nil
	}
	if err := t.provider.CheckOwnership(ctx, identity); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		reply.Reason, reply.Detail = tape.Reason(err), usertext.Describe(err)
		if errors.Is(err, tape.ErrBusy) {
			reply.Device.Busy = true
			reply.Device.Detail = usertext.Describe(err)
			reply.Reason = entity.DeviceReason_DEVICE_REASON_BUSY
		}
		return reply, nil
	}

	// The provider reports observations; only unknown issued-command outcomes retain exclusion.
	observed, err := t.provider.Inspect(ctx, identity)
	retain = errors.Is(err, tape.ErrUncertain)
	if retain {
		t.queue.MarkUnavailable(key, "The drive did not confirm its last command. Check the drive and its cable. Then restart the service.")
	}
	if observed == nil {
		if err != nil {
			return nil, fmt.Errorf("inspect Tape device failed, %w", err)
		}
		return nil, fmt.Errorf("inspect Tape device returned no report")
	}
	observed.Device = reply.Device
	if retain {
		observed.Device.Busy = true
		observed.Device.Detail = "The drive did not confirm its last command. Check the drive and its cable. Then restart the service."
	}
	if err != nil && !retain && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return observed, nil
}
