package device

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

var _ Devices = (*Discs)(nil)

// DiscScripts are the user-owned scripts that identify, mount, unmount and burn a Disc.
type DiscScripts struct {
	Info   string
	Mount  string
	Umount string
	Burn   string
}

// Discs are the configured Disc devices. They are leased by their canonical block device, identified by
// the Disc information script and unavailable through the Queue while a failed cleanup is investigated.
type Discs struct {
	queue   *Queue
	devices []string
	scripts DiscScripts
	work    string
}

// NewDiscs serves the configured Disc devices, leasing them in queue. work is the directory the
// identification script's output files are made under.
func NewDiscs(queue *Queue, devices []string, scripts DiscScripts, work string) *Discs {
	return &Discs{queue: queue, devices: devices, scripts: scripts, work: work}
}

// discKey leases a Disc device by its canonical block device, so two spellings of one drive share a
// lease as Tape aliases do. A path that cannot be resolved keeps its configured spelling.
func discKey(device string) string {
	return "disc:" + canonical(device)
}

// CheckConfigured refuses a device that is not one of the configured Disc devices, by its configured
// spelling.
func (d *Discs) CheckConfigured(device string) error {
	if slices.Contains(d.devices, device) {
		return nil
	}
	return usertext.With(fmt.Errorf("Disc device is not configured, device=%q", device), "This Disc device is not in the configuration file. Select a configured device.")
}

// List reports the configured Disc devices ordered by configured name, without hardware access.
func (d *Discs) List(context.Context) []*entity.DeviceSummary {
	summaries := make([]*entity.DeviceSummary, 0, len(d.devices))
	for _, device := range d.devices {
		key := discKey(device)
		summary := &entity.DeviceSummary{Device: device, Kind: entity.DeviceKind_DEVICE_KIND_DISC, Busy: d.queue.Held(key)}
		if summary.Busy {
			summary.Detail = d.queue.Unavailable(key)
			if summary.Detail == "" {
				summary.Detail = "Disc device is in use"
			}
		}
		summaries = append(summaries, summary)
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Device < summaries[j].Device })
	return summaries
}

// Inspect identifies the Disc in a configured device without waiting for it, holding the device's
// lease only while it identifies.
func (d *Discs) Inspect(ctx context.Context, device string) (*Inspection, error) {
	if device == "" {
		return nil, fmt.Errorf("%w: inspect Disc device is empty", ErrInvalidInput)
	}
	release, acquired, err := d.TryAcquire(device)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, usertext.With(fmt.Errorf("inspect Disc device is busy, device=%q", device), "Another operation uses this device. Wait until it ends. Then start again.")
	}
	defer release()

	// Invoke the configured identity adapter only while holding the device lease.
	identified, err := d.identify(ctx, device, nil)
	if err != nil {
		return nil, fmt.Errorf("inspect Disc failed, %w", err)
	}
	return &Inspection{Identification: identified}, nil
}

// TryAcquire reserves a configured Disc device without waiting.
func (d *Discs) TryAcquire(device string) (func(), bool, error) {
	if err := d.CheckConfigured(device); err != nil {
		return nil, false, err
	}
	release, acquired := d.queue.TryAcquire(discKey(device))
	return release, acquired, nil
}

// Acquire waits for a configured Disc device and holds it until the leases are released.
func (d *Discs) Acquire(ctx context.Context, leases *Leases, device string, onWait func()) error {
	if err := d.CheckConfigured(device); err != nil {
		return err
	}
	return leases.Acquire(ctx, discKey(device), onWait)
}

// Identify runs the Disc information script in a device the attempt holds and reports the disc. An
// empty identity means the disc has no filesystem; Blank reports a disc that was never written.
func (d *Discs) Identify(ctx context.Context, _ *Leases, device string, logger *logrus.Logger) (*Identification, error) {
	return d.identify(ctx, device, logger)
}

func (d *Discs) identify(ctx context.Context, device string, logger *logrus.Logger) (*Identification, error) {
	if d.scripts.Info == "" {
		return nil, usertext.With(fmt.Errorf("the Disc information script is not configured (scripts.disc.info); it identifies every Disc"), "No Disc information script is configured. Set scripts.disc.info. Then restart the service.")
	}
	report, err := runIdentification(ctx, logger, d.work, d.scripts.Info, "Disc", device)
	if err != nil {
		return nil, err
	}

	// A Disc's identity is its filesystem UUID, empty when it has none, and the format tells the
	// mount script which filesystem to mount.
	if report.Identity == nil {
		return nil, fmt.Errorf("read Disc info failed: missing identity field, device=%q", device)
	}
	identity := strings.TrimSpace(*report.Identity)
	if identity != "" && report.Format != "iso9660" && report.Format != "udf" {
		return nil, usertext.With(fmt.Errorf("read Disc info failed: format must be iso9660 or udf for a Disc with an identity, got %q, device=%q", report.Format, device), "YATM supports only ISO 9660 and UDF discs. Load another disc.")
	}
	return report.Identification(identity), nil
}
