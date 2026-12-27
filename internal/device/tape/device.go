package tape

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

// Operation determines preparation; only explicit Format authorizes destructive initialization.
type Operation uint8

const (
	Read Operation = iota + 1
	Append
	Format
	// Navigate prepares like Read for LOCATE and READ POSITION alone: no record is transferred, so a
	// multipartition cartridge is accepted.
	Navigate
)

// Device owns one opened transport and captured session controls under its caller's attempt lease.
// SSC command/page semantics establish applicability; model names never authorize an operation.
type Device struct {
	transport         Transport
	report            *entity.InspectDeviceResponse
	navigation        *Navigation
	records           Records
	operation         Operation
	original          []byte
	prepared          []byte
	partition         []byte
	partitionOriginal []byte
	partitionChanged  bool
	changed           bool
	dceChanged        bool // The write compression enable bit was changed and needs restoration.
	selectorChanged   bool
	cleanup           sync.Once
	cleanupErr        error
	geometry          *WrapMap
	cmPending         bool
	actualPartitions  uint32
}

// NewDevice consumes an opened transport and performs the same passive inspection as the RPC.
func NewDevice(ctx context.Context, identity Identity, transport Transport) (*Device, error) {
	// Inspection never positions or changes the opened drive; construction failure owns its release.
	if transport == nil {
		return nil, fmt.Errorf("Tape transport is missing")
	}
	device := &Device{transport: transport}
	_, err := device.inspect(ctx, identity)
	if err != nil {
		if closeErr := transport.Close(); closeErr != nil {
			return nil, errors.Join(err, &UncertainError{Cause: fmt.Errorf("close Tape transport after inspection failed, %w", closeErr)})
		}
		return nil, err
	}
	return device, nil
}

// loadReadyTimeout bounds LOAD retries after unit attention and the readiness wait that follows,
// as the bundled identification script bounds its wait after `mt load`.
const loadReadyTimeout = time.Minute

// LoadDevice loads the cartridge on an opened transport, waits until the drive reports it ready and
// then inspects it as NewDevice does. An empty drive returns its NOT READY rejection; an uncertain
// LOAD leaves the transport refusing every later command. Failure closes the transport.
func LoadDevice(ctx context.Context, identity Identity, transport Transport) (*Device, error) {
	if transport == nil {
		return nil, fmt.Errorf("Tape transport is missing")
	}
	if err := loadReady(ctx, transport); err != nil {
		if closeErr := transport.Close(); closeErr != nil {
			return nil, errors.Join(err, &UncertainError{Cause: fmt.Errorf("close Tape transport after load failed, %w", closeErr)})
		}
		return nil, err
	}
	return NewDevice(ctx, identity, transport)
}

func loadReady(ctx context.Context, transport Transport) error {
	// A unit attention, such as a medium change, is reported once instead of performing the command.
	deadline := time.Now().Add(loadReadyTimeout)
	var err error
	for {
		err = (Records{Transport: transport, Timeout: 10 * time.Minute}).load(ctx)
		var failure *CommandError
		if !errors.As(err, &failure) || errors.Is(err, ErrUncertain) || !unitAttention(failure) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("load Tape failed, %w", err)
	}

	// The synchronous LOAD completes after threading; TEST UNIT READY consumes any remaining unit
	// attention and waits while the drive reports it is becoming ready.
	for {
		_, err = query(ctx, transport, []byte{0, 0, 0, 0, 0, 0}, 0)
		var failure *CommandError
		if err == nil || !errors.As(err, &failure) || errors.Is(err, ErrUncertain) || time.Now().After(deadline) {
			return err
		}
		switch {
		case unitAttention(failure):
		case currentCommand(failure) && failure.Sense.Key == 2 && failure.Sense.ASC == 4 && failure.Sense.ASCQ == 1:
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return errors.Join(err, ctx.Err())
			case <-timer.C:
			}
		default:
			return err
		}
	}
}

// Report returns a request-owned observation snapshot, never a durable write authorization.
func (d *Device) Report() *entity.InspectDeviceResponse {
	return proto.Clone(d.report).(*entity.InspectDeviceResponse)
}

// Configure establishes SSC record access and captures controls before mutation.
// FORMAT configures layout before the Tape script and writes no data; later access relies on that script's preparation.
// A failed preparation keeps the Device open: its caller's Cleanup or Finish restores what it changed.
func (d *Device) Configure(ctx context.Context, profile *entity.TarFormat, operation Operation) (Records, error) {
	if profile == nil {
		return Records{}, fmt.Errorf("Tape record policy is missing")
	}
	if err := entity.ValidateTarRecordPolicy(profile.GetRecordMode(), profile.GetRecordBytes()); err != nil {
		return Records{}, err
	}
	anyLayout := operation == Navigate
	if anyLayout {
		operation = Read
	}
	if operation < Read || operation > Format || profile.GetRecordBytes() > MaxTransferBytes {
		return Records{}, fmt.Errorf("Tape operation or record size is unsupported")
	}
	if operation != Read {
		d.invalidateGeometry()
	}
	if !d.report.GetTape().GetMediumPresent() || d.report.Reason == entity.DeviceReason_DEVICE_REASON_NOT_READY {
		return Records{}, usertext.With(fmt.Errorf("Tape medium is not ready"), "No Tape is loaded, or the drive is not ready. Load a Tape. Then start again.")
	}

	// An SPC-3 sequential-access device supplies the SSC-2/3 baseline, not vendor-specific forms.
	inquiry, err := query(ctx, d.transport, []byte{0x12, 0, 0, 0, 96, 0}, 96)
	if err != nil {
		return Records{}, err
	}
	if len(inquiry) < 36 || inquiry[0]&0x1f != 1 || inquiry[2] < 5 || inquiry[3]&0x0f != 2 {
		return Records{}, fmt.Errorf("standard sequential-device command scope is not established")
	}
	mode := RecordMode{MaximumBytes: int(profile.GetRecordBytes()), WarningCounts: true}
	fixed := byte(0)
	if profile.GetRecordMode() == entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED {
		mode.FixedBytes = mode.MaximumBytes
		fixed = 1
	}
	limits := feature(d.report, entity.DeviceFeatureKind_DEVICE_FEATURE_KIND_SEQUENTIAL_READ).GetRecords()
	if limits == nil || limits.MinimumBytes == nil || limits.AlignmentBytes == nil ||
		profile.GetRecordBytes() < limits.GetMinimumBytes() || limits.MaximumBytes != nil && profile.GetRecordBytes() > limits.GetMaximumBytes() ||
		limits.GetAlignmentBytes() == 0 || (profile.GetRecordBytes()-limits.GetMinimumBytes())%limits.GetAlignmentBytes() != 0 {
		return Records{}, usertext.With(fmt.Errorf("selected record is outside observed block limits"), "This drive does not support this record size. Use a different record size or drive.")
	}
	if mode.FixedBytes == 0 && (limits.Variable != nil && !limits.GetVariable() || limits.GetMinimumBytes() > 512 || limits.GetAlignmentBytes() > 512) {
		return Records{}, usertext.With(fmt.Errorf("variable tar records are outside observed block limits"), "This drive does not support variable records. Select the fixed record mode.")
	}
	if reserve, ok := d.transport.(interface {
		EnsureTransfer(context.Context, int) error
	}); ok {
		if err := reserve.EnsureTransfer(ctx, mode.MaximumBytes); err != nil {
			return Records{}, err
		}
	}

	// Read current non-secret controls and required medium facts before any MODE SELECT or write.
	current, pages, err := d.readMode(ctx, false)
	if err != nil {
		return Records{}, err
	}
	if len(current) < 16 || binary.BigEndian.Uint16(current[6:8]) != 8 {
		return Records{}, fmt.Errorf("record mode descriptor is unavailable")
	}
	configuration := pages[0x10]
	if len(configuration) < 16 || operation != Format && configuration[3] != 0 || operation != Read && (configuration[10]>>5 > 2 || configuration[10]&0x10 == 0) {
		return Records{}, fmt.Errorf("partition zero and EOD generation are not established")
	}
	compression := pages[0x0f]
	if operation != Read {
		if (current[3]&0x70)>>4 > 2 {
			return Records{}, fmt.Errorf("buffered-write mode is outside the standard scope")
		}
		if len(compression) != 0 && len(compression) < 16 {
			return Records{}, ErrMalformed
		}
		if current[3]&0x80 != 0 {
			return Records{}, usertext.With(fmt.Errorf("Tape medium is write protected"), "The Tape is write-protected. Move its write-protect switch. Then start again.")
		}
		medium := pages[0x1d]
		if len(medium) < 32 || medium[2]&1 != 0 {
			return Records{}, fmt.Errorf("rewritable medium prerequisites are unavailable")
		}
	}
	if err := d.requireCommand(ctx, []byte{0x08, fixed, 0xff, 0xff, 0xff, 0}, true); err != nil {
		return Records{}, err
	}
	if err := d.requireCommand(ctx, []byte{1, 0, 0, 0, 0, 0}, true); err != nil {
		return Records{}, err
	}
	if operation != Read {
		for _, form := range [][]byte{{0x0a, fixed, 0xff, 0xff, 0xff, 0}, {0x10, 0, 0xff, 0xff, 0xff, 0}} {
			if err := d.requireCommand(ctx, form, true); err != nil {
				return Records{}, err
			}
		}
	}

	// A multipartition FORMAT requires an explicit, supported delayed single-partition transition.
	count, err := d.actualPartitionCount(ctx, pages[0x11])
	if err != nil {
		return Records{}, err
	}
	d.report.GetTape().PartitionCount = proto.Uint32(count)
	if operation == Format {
		partition := pages[0x11]
		if count != 1 && len(partition) < 8 {
			return Records{}, fmt.Errorf("Tape partition layout is unknown")
		}
		if count != 1 {
			if err := d.preparePartition(ctx, partition, current[3]); err != nil {
				return Records{}, err
			}
		}
	} else if count != 1 && !anyLayout {
		return Records{}, usertext.With(fmt.Errorf("tar access requires a known single partition"), "This Tape has more than one partition, so it is not a tar Tape. Select the LTFS format.")
	}

	// FORMAT may leave an LTFS partition only through an explicitly reported partition-zero form.
	if operation == Format && configuration[3] != 0 {
		form := make([]byte, 16)
		form[0], form[1] = 0x92, 2
		if err := d.requireCommand(ctx, form, false); err != nil {
			return Records{}, err
		}
		if d.original == nil {
			d.original = sessionMode(current, compression, configuration, blockLength(current))
		}
		motion := Records{Transport: d.transport, Mode: mode, Timeout: 10 * time.Minute}
		if err := motion.Locate(ctx, 0, 0); err != nil {
			return Records{}, err
		}
		current, pages, err = d.readMode(ctx, false)
		if err != nil {
			return Records{}, err
		}
		if len(pages[0x10]) < 16 || pages[0x10][3] != 0 {
			return Records{}, &UncertainError{Cause: fmt.Errorf("partition-zero motion was not confirmed")}
		}
		compression = pages[0x0f]
		configuration = pages[0x10]
	}

	// FORMAT/APPEND force drive compression off without replacing algorithm IDs; READ leaves it untouched.
	var selectedCompression, selectedConfiguration []byte
	if operation != Read {
		selectedCompression, selectedConfiguration, err = compressionOff(pages)
		if err != nil {
			return Records{}, err
		}
	}
	if d.original == nil {
		d.original = sessionMode(current, compression, configuration, blockLength(current))
	}
	desired := sessionMode(current, selectedCompression, selectedConfiguration, uint32(mode.FixedBytes))
	d.prepared = desired
	var beforeCompression, beforeConfiguration []byte
	if len(selectedCompression) != 0 {
		beforeCompression = compression
	}
	if len(selectedConfiguration) != 0 {
		beforeConfiguration = configuration
	}
	before := sessionMode(current, beforeCompression, beforeConfiguration, blockLength(current))
	if !bytes.Equal(desired, before) {
		if err := d.requireCommand(ctx, []byte{0x55, 0x10, 0, 0, 0, 0, 0, 0xff, 0xff, 0}, true); err != nil {
			return Records{}, err
		}
		selected := map[byte][]byte{0x0f: selectedCompression, 0x10: selectedConfiguration}
		if compressionControlsDiffer(pages, selected) {
			_, changes, err := d.readMode(ctx, true)
			if err != nil {
				return Records{}, err
			}
			if err := checkCompressionChanges(pages, selected, changes); err != nil {
				return Records{}, err
			}
		}
		d.changed = true
		d.dceChanged = d.dceChanged || len(selectedCompression) != 0 && (compression[2]^selectedCompression[2])&0x80 != 0
		d.selectorChanged = d.selectorChanged || len(selectedConfiguration) != 0 && configuration[14] != selectedConfiguration[14]
		if err := d.selectMode(ctx, desired, operation != Read); err != nil {
			return Records{}, err
		}
	}
	d.records, d.operation = Records{Transport: d.transport, Mode: mode, Timeout: 10 * time.Minute}, operation
	d.actualPartitions = count
	d.records.invalidateGeometry = d.invalidateGeometry
	if d.navigation != nil {
		d.navigation.records.invalidateGeometry = d.invalidateGeometry
	}
	return d.records, nil
}

// Initialize establishes partition zero/BOT; the first completed Tape file establishes the new recorded EOD.
func (d *Device) Initialize(ctx context.Context) error {
	// Only the explicitly configured FORMAT path may alter the physical cartridge layout.
	if d.operation != Format {
		return fmt.Errorf("Tape initialization requires FORMAT preparation")
	}
	d.invalidateGeometry()
	if err := d.records.Rewind(ctx); err != nil {
		return err
	}
	if d.partition == nil {
		d.actualPartitions = 1
		return nil
	}

	// POFM keeps the partition page pending until a non-immediate FORMAT commits the transition.
	d.partitionChanged = true
	if err := d.selectMode(ctx, d.partition, false); err != nil {
		return err
	}
	response, err := d.transport.Execute(ctx, Command{CDB: []byte{4, 0, 1, 0, 0, 0}, Direction: NoData, Timeout: 24 * time.Hour, validate: controlResponse})
	if err != nil {
		return err
	}
	if err := CheckResponse(response); err != nil {
		return err
	}
	count, err := d.partitionCount(ctx)
	if err != nil || count != 1 {
		return errors.Join(err, fmt.Errorf("formatted single-partition layout was not confirmed"))
	}
	d.report.GetTape().PartitionCount = proto.Uint32(1)
	d.actualPartitions = 1
	d.partitionChanged = false
	d.changed = true
	if err := d.selectMode(ctx, d.prepared, true); err != nil {
		return err
	}
	if err := d.records.Rewind(ctx); err != nil {
		return err
	}
	return nil
}

// Cleanup restores captured controls after commands settle and releases the opened transport.
func (d *Device) Cleanup(ctx context.Context) error {
	return d.release(ctx, false)
}

// Finish restores owned controls and unloads the cartridge before closing, whether or not the
// caller's work succeeded. A Transport that lost trust in a command outcome refuses the unload.
func (d *Device) Finish(ctx context.Context) error {
	return d.release(ctx, true)
}

func (d *Device) release(ctx context.Context, unload bool) error {
	d.cleanup.Do(func() {
		// Withdraw every shared snapshot before cleanup can release or lose the opened session.
		d.invalidateGeometry()

		// Restoration failure is physical unavailability even if its command had a known rejection.
		if d.partitionChanged {
			if err := d.selectMode(ctx, d.partitionOriginal, false); err != nil {
				d.cleanupErr = errors.Join(d.cleanupErr, &UncertainError{Cause: fmt.Errorf("restore pending partition controls failed, %w", err)})
			}
		}
		if d.changed {
			if err := d.restoreMode(ctx); err != nil {
				d.cleanupErr = errors.Join(d.cleanupErr, &UncertainError{Cause: fmt.Errorf("restore Tape session mode failed, %w", err)})
			}
		}
		if unload && d.cleanupErr == nil {
			if err := (Records{Transport: d.transport, Timeout: 10 * time.Minute}).Unload(ctx); err != nil {
				d.cleanupErr = &UncertainError{Cause: fmt.Errorf("unload Tape failed, %w", err)}
			}
		}
		d.cleanupErr = errors.Join(d.cleanupErr, d.transport.Close())
	})
	return d.cleanupErr
}
