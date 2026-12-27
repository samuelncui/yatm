package media

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

// tarBackend is the Backend of a tar Tape. It composes the leased device.Tape, which gives raw access
// and runs the user's Encrypt script, with the tar record and navigation helpers and the shared Tape
// helper. Only tar relocates a member after a medium error.
type tarBackend struct {
	tapes *device.Tapes
}

var _ Backend = (*tarBackend)(nil)

// AdmitTarWrite admits a tar write against the registered record of its barcode, which is nil for none:
// the common FORMAT and APPEND eligibility of a Tape write, and for APPEND the immutable registered tar
// profile, the options the request may restate, and a decodable stored key. It resolves the target to
// the profile the write runs with. The Backend admits under its lease, and a device inspection answers
// the same question without one.
func AdmitTarWrite(target *entity.ArchiveMediaTarget, stored *Descriptor) (*entity.ArchiveMediaTarget, error) {
	resolved, err := AdmitTapeWrite(target, stored)
	if err != nil {
		return nil, err
	}
	if resolved.Mode != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND {
		return resolved, nil
	}
	registered := stored.Profile.GetTape()
	if err := entity.ValidateTarProfile(registered.GetTar()); err != nil {
		return nil, err
	}
	options := proto.Clone(registered.GetTar()).(*entity.TarFormat)
	if given := resolved.GetProfile().GetTape().GetTar(); given != nil && !proto.Equal(options, entity.MergeTarFormat(options, given)) {
		return nil, usertext.With(fmt.Errorf("APPEND options differ from the immutable Tape profile"), "APPEND uses the options that are on this Tape. Do not change them.")
	}
	resolved.Profile = entity.NewTapeProfile(options, "")
	key, err := device.DecodeTapeKey(registered.EncryptionKey)
	clear(key)
	return resolved, err
}

// encryptNewTape generates the key of a FORMAT's new Tape into its profile and runs the Encrypt script
// with it. The key file is removed as soon as the script exits.
func encryptNewTape(ctx context.Context, a *Attempt, tapes *device.Tapes, handle *device.Tape, media *Descriptor) error {
	tapeDir, err := a.TapeDir(ctx, media.Identity)
	if err != nil {
		return err
	}
	encoded, keyPath, recycle, err := tapes.NewKey()
	if err != nil {
		return err
	}
	media.Profile.GetTape().EncryptionKey = encoded
	defer recycle()
	return handle.Encrypt(ctx, keyPath, media.Identity, media.Name, tapeDir)
}

// encryptStoredTape runs the Encrypt script with the key the registered Media retains. The key file is
// removed as soon as the script exits.
func encryptStoredTape(ctx context.Context, a *Attempt, tapes *device.Tapes, handle *device.Tape, media *Descriptor) error {
	tapeDir, err := a.TapeDir(ctx, media.Identity)
	if err != nil {
		return err
	}
	keyPath, recycle, err := tapes.RestoreKey(media.Profile.GetTape().EncryptionKey)
	if err != nil {
		return err
	}
	defer recycle()
	return handle.Encrypt(ctx, keyPath, media.Identity, media.Name, tapeDir)
}

// encryptAndReopen hands the drive to the Encrypt script and takes it back: it closes the descriptor
// that only looked at the cartridge, runs encrypt, and opens a fresh descriptor after the script's
// LOAD. A failed script or reopen holds no descriptor, so the matching cartridge is unloaded through a
// new one. The caller's descriptor is spent whatever the outcome.
func encryptAndReopen(ctx context.Context, handle *device.Tape, prepared *tape.Device, encrypt func(context.Context) error) (*tape.Device, error) {
	if err := handle.Close(ctx, prepared); err != nil {
		return nil, err
	}
	if err := encrypt(ctx); err != nil {
		return nil, unloadAfterFailure(ctx, handle, err)
	}
	reopened, err := handle.OpenRaw(ctx)
	if err != nil {
		return nil, unloadAfterFailure(ctx, handle, err)
	}
	return reopened, nil
}

// checkTarReadProfile requires a tar Media's profile to be valid and its stored key decodable before
// any script runs.
func checkTarReadProfile(profile *entity.MediaProfile) error {
	if err := entity.ValidateTarProfile(profile.GetTape().GetTar()); err != nil {
		return err
	}
	key, err := device.DecodeTapeKey(profile.GetTape().EncryptionKey)
	clear(key)
	return err
}

// Describe is the profile of a tar Tape without a record: the type, serial number and label the
// cartridge reported, and the record policy and key the user gave, both required.
func (*tarBackend) Describe(identified *device.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error) {
	profile := given.GetTape()
	if profile.GetEncryptionKey() == "" {
		return nil, usertext.With(fmt.Errorf("a tar Tape is read with its key; give it"), "YATM needs the key to read a tar Tape. Enter the key.")
	}
	return identified.Describe(entity.NewTapeProfile(entity.NewTarFormat(profile.GetTar().GetRecordMode(), profile.GetTar().GetRecordBytes()), profile.GetEncryptionKey())), nil
}

// OpenRead prepares the identified Tape of the selected Media for reading: the raw descriptor that
// proves the record policy and the position map, handed to the Encrypt script and taken back. A raw tar
// read restores owned controls and unloads the cartridge whether it succeeded, failed or was canceled.
func (b *tarBackend) OpenRead(
	ctx context.Context, a *Attempt, target *entity.ReadMediaTarget, media *Descriptor, identified *device.Identification,
) (session ReadSession, returnErr error) {
	// The Job admitted this Media's identity; its profile and key are proven before any hardware moves.
	if err := checkTarReadProfile(media.Profile); err != nil {
		return nil, err
	}
	devicePath := target.GetDevice()

	// Freeze model selection independently of the cartridge identity checks.
	settings, err := a.TapeSettings(ctx, devicePath)
	if err != nil {
		return nil, err
	}

	// Preparation and all cleanup share the attempt lease taken at admission.
	// The attempt identified the cartridge under this lease; a different one stays loaded, as in LTFS.
	if err := checkTapeIdentity(identified, media.Identity); err != nil {
		return nil, err
	}
	handle := b.tapes.Open(a.Leases, devicePath, a.Logger)
	prepared, err := handle.LoadRaw(ctx)
	if err != nil {
		return nil, err
	}

	// One session owns release and invalidates its position map. Its identity matches, so every
	// release unloads the cartridge.
	valid := new(atomic.Bool)
	valid.Store(true)
	release := func(ctx context.Context) error {
		if prepared == nil {
			return nil
		}
		err := handle.Unload(ctx, prepared)
		valid.Store(false)
		return err
	}
	defer func() {
		if session == nil {
			returnErr = errors.Join(returnErr, release(ctx))
		}
	}()

	// Give the adapter exclusive device access, then observe a fresh descriptor after its LOAD.
	prepared, err = encryptAndReopen(ctx, handle, prepared, func(ctx context.Context) error {
		return encryptStoredTape(ctx, a, b.tapes, handle, media)
	})
	if err != nil {
		return nil, err
	}

	// Apply the frozen record policy after the script hands the device back to a fresh descriptor.
	profile := media.Profile.GetTape().GetTar()
	records, err := prepared.Configure(ctx, profile, tape.Read)
	if err != nil {
		return nil, err
	}
	if err := records.Rewind(ctx); err != nil {
		return nil, err
	}
	navigator, err := prepareTarNavigator(ctx, a.Logger, prepared)
	if err != nil {
		return nil, err
	}

	// Optional estimates use the admitted settings and the actual prepared drive, never its path.
	parameters, parameterSource, parameterReason := settings.ReadParameters(prepared.Report())
	timing := parameters.GetReading()
	logTarPolicy(ctx, a.Logger, devicePath, "READ", media.Profile.GetTape())

	// Both read orders share action costing; only AUTO exposes the optional ordering provider.
	var readModel *ReadCostModel
	positionSource := ""
	readReason := parameterReason
	if parameters != nil && navigator != nil {
		started := time.Now()
		geometry, err := prepared.Geometry(ctx)
		if err != nil {
			return nil, err
		}
		logReadDirectoryPreparation(ctx, a.Logger, devicePath, started, prepared.Report(), "Tape read directory preparation")

		var positionMap *tapePositionMap
		readModel, positionMap, readReason = tarReadCostModel(parameters, profile, geometry, valid.Load, settings.MinimumGain)
		if positionMap != nil {
			positionSource = positionMap.Source
		}
	} else if navigator == nil {
		readReason = "An eligible standard READ POSITION/LOCATE pairing is unavailable"
	}

	// Decide the read order once, without changing the frozen model mid-session: orderReason is why the
	// Session offers none, empty when the requested AUTO order has a usable model.
	completion := tapeReadCompletion(parameters)
	if readModel != nil && completion == nil {
		readReason = "Normal Tape unload timing is unavailable"
	}
	effectiveReadOrder, orderReason := entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, readReason
	switch {
	case settings.ReadOrder != entity.TapeReadOrder_TAPE_READ_ORDER_AUTO:
		orderReason = "LOGICAL read order selected"
	case readModel != nil && completion != nil:
		effectiveReadOrder, orderReason = settings.ReadOrder, ""
	}
	record := newPreparedRead(a, devicePath, media, settings.ReadOrder, readReason)
	record.value.EffectiveOrder = effectiveReadOrder.String()
	record.value.ParametersSource, record.value.ParametersReference = parameterSource, parameters.GetSourceReference()
	record.value.ApplicabilityReason, record.value.PositionSource = parameterReason, positionSource
	record.publish(ctx, "tar read order", readReason)

	// Transfer the prepared reader to the content session.
	return newTarReadSession(records, TarSessionOptions{
		Media: media.WithCapacity(identified.Capacity()), Mode: records.Mode, Release: release, Navigator: navigator,
		ReadOrderReason: orderReason, ReadModel: readModel,
		ReadPlanningBudget: settings.PlanningBudget,
		ReadOrderPlanned:   record.planned,
		ReadTiming:         timing, ReadCompletion: completion, Buffer: a.Buffer,
	})
}

// tarWriteOpening is the leased drive of one tar write while its Tape is prepared. prepared is nil
// once a failed hand-off to the Encrypt script left no descriptor.
type tarWriteOpening struct {
	attempt  *Attempt
	tapes    *device.Tapes
	handle   *device.Tape
	device   string
	prepared *tape.Device
}

// tarWriteStart is where a prepared tar write begins: the Media, its record stream and the Tape file
// and byte offset of its first byte.
type tarWriteStart struct {
	media   *Descriptor
	records tape.Records
	file    uint64
	offset  uint64
}

// release unloads the cartridge; its identity matches, so every release unloads it.
func (o *tarWriteOpening) release(ctx context.Context) error {
	if o.prepared == nil {
		return nil
	}
	return o.handle.Unload(ctx, o.prepared)
}

// handOver runs the existing adapter once before the fresh label or APPEND tail observations.
func (o *tarWriteOpening) handOver(ctx context.Context, encrypt func(context.Context) error) (err error) {
	o.prepared, err = encryptAndReopen(ctx, o.handle, o.prepared, encrypt)
	return err
}

// format initializes the partition before any script can load a key or reposition the medium, hands the
// drive to the Encrypt script and starts at BOT of the new Tape. The FORMAT options passed the request
// check; the new Media is built from them before any mutation.
func (o *tarWriteOpening) format(ctx context.Context, target *entity.ArchiveMediaTarget, identified *device.Identification) (tarWriteStart, error) {
	options := target.GetProfile().GetTape().GetTar()
	media := newTapeDescriptor(target, identified, entity.NewTarFormat(options.GetRecordMode(), options.GetRecordBytes()), "")
	profile := media.Profile.GetTape().GetTar()
	if _, err := o.prepared.Configure(ctx, profile, tape.Format); err != nil {
		return tarWriteStart{}, err
	}
	if err := o.prepared.Initialize(ctx); err != nil {
		return tarWriteStart{}, err
	}
	if err := assignTarBarcode(ctx, o.prepared, media.Identity, identified); err != nil {
		return tarWriteStart{}, err
	}
	if err := o.handOver(ctx, func(ctx context.Context) error { return encryptNewTape(ctx, o.attempt, o.tapes, o.handle, media) }); err != nil {
		return tarWriteStart{}, err
	}

	// Apply the cartridge record policy to the descriptor that will perform actual data I/O. BOT of a
	// new Tape establishes the first archive.
	logTarPolicy(ctx, o.attempt.Logger, o.device, target.GetMode().String(), media.Profile.GetTape())
	records, err := o.prepared.Configure(ctx, profile, tape.Append)
	if err != nil {
		return tarWriteStart{}, err
	}
	if err := records.Rewind(ctx); err != nil {
		return tarWriteStart{}, err
	}
	return tarWriteStart{media: media, records: records}, nil
}

// appendTo hands the drive to the Encrypt script with the registered key and starts after the proven
// physical tail of the registered Tape.
func (o *tarWriteOpening) appendTo(ctx context.Context, target *entity.ArchiveMediaTarget, stored *Descriptor) (tarWriteStart, error) {
	profile := stored.Profile.GetTape().GetTar()
	if err := o.handOver(ctx, func(ctx context.Context) error { return encryptStoredTape(ctx, o.attempt, o.tapes, o.handle, stored) }); err != nil {
		return tarWriteStart{}, err
	}

	// Apply the cartridge record policy to the descriptor that will perform actual data I/O.
	logTarPolicy(ctx, o.attempt.Logger, o.device, target.GetMode().String(), stored.Profile.GetTape())
	records, err := o.prepared.Configure(ctx, profile, tape.Read)
	if err != nil {
		return tarWriteStart{}, err
	}

	// The first data record of Tape file 0 proves the saved key and record policy before anything
	// is written. A filemark or recorded EOD at BOT, a Tape holding no data, passes as it has no record to prove.
	if err := verifyTarFirstRecord(ctx, records); err != nil {
		return tarWriteStart{}, err
	}

	// Recorded EOD follows every earlier Tape file's full records and filemarks; the proven physical tail
	// establishes the next standalone archive and the byte offset of its first byte.
	started := time.Now()
	end, err := o.prepared.VerifyAppendTail(ctx)
	if err != nil {
		return tarWriteStart{}, err
	}
	offset, known := entity.TarOffset(end.Object, end.File, profile.GetRecordBytes())
	if !known {
		return tarWriteStart{}, fmt.Errorf("tar APPEND end of data cannot establish the next Tape file offset, object=%d file=%d", end.Object, end.File)
	}
	o.attempt.Logger.WithContext(ctx).WithFields(map[string]any{
		"device": o.device, "elapsed_ms": time.Since(started).Milliseconds(),
		"next_archive": end.File, "offset_bytes": offset,
	}).Info("tar APPEND tail verified")

	// Only a proven tail may establish the immutable APPEND write controls.
	records, err = o.prepared.Configure(ctx, profile, tape.Append)
	if err != nil {
		return tarWriteStart{}, err
	}
	return tarWriteStart{media: stored, records: records, file: end.File, offset: offset}, nil
}

// OpenWrite prepares a tar FORMAT or APPEND. In order, it holds the drive, decides FORMAT or APPEND
// eligibility from the record of the barcode, identifies the cartridge under the lease and rejects a
// different loaded Tape, loads it raw, and, as the scripts require, hands the drive to the Encrypt
// script before the label or the APPEND tail is observed.
func (b *tarBackend) OpenWrite(ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget) (session WriteSession, returnErr error) {
	target, stored, err := holdTapeWrite(ctx, a, b.tapes, target, AdmitTarWrite)
	if err != nil {
		return nil, err
	}

	// The attempt holds the admission lease through initialization, adapter handoff and content settlement.
	identified, err := identifyTapeWrite(ctx, a, b.tapes, target)
	if err != nil {
		return nil, err
	}

	// Device cadence is attempt-local for FORMAT and APPEND.
	devicePath := target.GetDevice()
	settings, err := a.TapeSettings(ctx, devicePath)
	if err != nil {
		return nil, err
	}
	handle := b.tapes.Open(a.Leases, devicePath, a.Logger)
	prepared, err := handle.LoadRaw(ctx)
	if err != nil {
		return nil, err
	}
	opening := &tarWriteOpening{attempt: a, tapes: b.tapes, handle: handle, device: devicePath, prepared: prepared}
	release := opening.release
	defer func() {
		if session == nil {
			returnErr = errors.Join(returnErr, release(ctx))
		}
	}()

	// The Mode chooses the whole path once.
	var start tarWriteStart
	if target.GetMode() == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		start, err = opening.format(ctx, target, identified)
	} else {
		start, err = opening.appendTo(ctx, target, stored)
	}
	if err != nil {
		return nil, err
	}

	// Prepare optional navigation and capacity for the stream that will accept members.
	navigator, err := prepareTarNavigator(ctx, a.Logger, opening.prepared)
	if err != nil {
		return nil, err
	}
	capacity, err := prepareTarCapacity(ctx, a.Logger, opening.prepared, settings.CapacityPollInterval)
	if err != nil {
		return nil, err
	}

	// The drive forgets its counters at the unload, so from here on the release reads them first: a member
	// writes its parity before it has a Session, and a failure there ends a write too. A new Tape holds
	// nothing before this write.
	recorded := new(uint64)
	if target.GetMode() != entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		recorded = capacity.recordedBytes()
	}
	release = func(ctx context.Context) error {
		reportTarWrite(context.WithoutCancel(ctx), a, opening.prepared, recorded)
		return opening.release(ctx)
	}

	// Transfer cleanup ownership only after the real Session is complete.
	options := TarSessionOptions{
		Media: start.media, Mode: start.records.Mode, TapeFile: start.file, Offset: start.offset, Compression: a.Compression,
		Release: release, Logger: a.Logger, Navigator: navigator, Capacity: capacity, Buffer: a.Buffer,
		Existing: a.RecordedPaths(ctx, start.media),
	}
	if a.Series != nil {
		return openTapeSeries(ctx, a, start.records, options)
	}
	return NewTarWriteSession(start.records, options)
}
