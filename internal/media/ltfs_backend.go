package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/usertext"
)

// ltfsBackend is the Backend of an LTFS Tape. It composes the leased device.Tape, which runs the
// user's Encrypt, format, mount and unmount scripts, with the mounted-files helpers and the shared Tape
// helper. Only LTFS captures the Index its filesystem writes at unmount, and only LTFS observes the
// drive's wraps before the mount to order a read.
type ltfsBackend struct {
	tapes *device.Tapes
}

var _ Backend = (*ltfsBackend)(nil)

// Describe is the profile of an LTFS Tape without a record: the type, serial number and label the
// cartridge reported, and the key the user gave.
func (*ltfsBackend) Describe(identified *device.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error) {
	return identified.Describe(entity.NewTapeProfile(nil, given.GetTape().GetEncryptionKey())), nil
}

// ltfsReadSnapshot is what the pre-mount observation of a read learned: the frozen settings and the
// wraps the drive reported, copied so nothing keeps the raw descriptor.
type ltfsReadSnapshot struct {
	settings  *TapeSettings
	report    *entity.InspectDeviceResponse
	endpoints []tape.WrapEndpoint
	source    string
	reason    string
}

// ltfsSessionReadOrder is the read order of one read Session: its provider, the reason it has none,
// and its prepared-read record. valid ends with the Session.
type ltfsSessionReadOrder struct {
	provider ReadOrderProvider
	reason   string
	record   *preparedRead
	valid    atomic.Bool
}

var _ ReadSession = (*ltfsReadSession)(nil)

type ltfsReadSession struct {
	sessionInfo
	MountedFiles
	attempt    *Attempt
	device     string
	tape       *device.Tape
	tapeDir    string
	recycleKey func()
	readOrder  *ltfsSessionReadOrder
}

// OpenRead mounts the identified Tape of the selected Media, after the script that configures its
// encryption and the pre-mount observation that orders a read. A failure before the mount script runs
// unloads the matching cartridge, as failed tar work does.
func (b *ltfsBackend) OpenRead(
	ctx context.Context, a *Attempt, target *entity.ReadMediaTarget, media *Descriptor, identified *device.Identification,
) (result ReadSession, returnErr error) {
	// Check the loaded Tape against the selected Media. Admission leased the drive, and the active
	// attempt owns that lease through settlement, including failed construction.
	devicePath := target.GetDevice()
	handle := b.tapes.Open(a.Leases, devicePath, a.Logger)
	if err := checkTapeIdentity(identified, media.Identity); err != nil {
		return nil, err
	}
	barcode := media.Identity

	// A failure before the mount script runs unloads the matching cartridge, as failed tar work does.
	mounting := false
	defer func() {
		if result == nil && !mounting {
			returnErr = unloadAfterFailure(ctx, handle, returnErr)
		}
	}()

	// Validate the durable storage profile without depending on any runner's manifest schema.
	capabilities, err := CapabilitiesForProfile(media.Profile)
	if err != nil {
		return nil, err
	}
	profile := media.Profile.GetTape()

	// Configure encryption and mount the Tape before exposing a read Session.
	tapeDir, err := a.TapeDir(ctx, barcode)
	if err != nil {
		return nil, err
	}
	keyPath, recycleKey, err := b.tapes.RestoreKey(profile.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("restore Tape encryption key failed, %w", err)
	}
	defer func() {
		if result == nil {
			recycleKey()
		}
	}()
	if err := handle.Encrypt(ctx, keyPath, barcode, media.Name, tapeDir); err != nil {
		return nil, err
	}
	observation, err := observeLTFSReadOrder(ctx, a, handle, devicePath)
	if err != nil {
		return nil, err
	}
	mounting = true
	mountPoint, err := handle.Mount(ctx, tapeDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result == nil {
			returnErr = errors.Join(returnErr, handle.Unmount(context.WithoutCancel(ctx), mountPoint, tapeDir))
		}
	}()

	// Discard the mount-time snapshot so only the post-unmount Index counts.
	if err := os.Remove(filepath.Join(tapeDir, barcode+".schema")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove mounted LTFS index failed, barcode=%q, %w", barcode, err)
	}

	// The returned Session now owns the mount and key until Finalize.
	files, capabilities, err := openMountedFiles(ctx, mountPoint, media, capabilities)
	if err != nil {
		return nil, err
	}
	session := &ltfsReadSession{
		sessionInfo:  sessionInfo{Descriptor: media.WithCapacity(identified.Capacity()), Caps: capabilities},
		MountedFiles: files,
		attempt:      a, device: devicePath, tape: handle, tapeDir: tapeDir, recycleKey: recycleKey,
	}
	if err := session.prepareReadOrder(ctx, observation); err != nil {
		return nil, err
	}
	return session, nil
}

// observeLTFSReadOrder reads the frozen settings and, when the Device prefers the planned order, the
// wraps of the loaded cartridge through a raw descriptor that is closed again before LTFS mounts.
// Construction always leaves the native path available; only cancellation and an uncertain device
// outcome fail the observation.
func observeLTFSReadOrder(ctx context.Context, a *Attempt, handle *device.Tape, devicePath string) (*ltfsReadSnapshot, error) {
	settings, err := a.TapeSettings(ctx, devicePath)
	if err != nil {
		return nil, err
	}
	snapshot := &ltfsReadSnapshot{settings: settings}
	if settings.ReadOrder != entity.TapeReadOrder_TAPE_READ_ORDER_AUTO {
		snapshot.reason = "LOGICAL read order selected"
		return snapshot, nil
	}

	// The existing attempt owner acquires optional facts before LTFS owns physical I/O.
	prepared, err := handle.OpenRaw(ctx)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, tape.ErrUncertain) {
			return nil, err
		}
		snapshot.reason = fmt.Sprintf("LTFS pre-mount read model observation is unavailable: %v", err)
		return snapshot, nil
	}
	started := time.Now()
	geometry, observeErr := prepared.Geometry(ctx)
	snapshot.report = prepared.Report()
	logReadDirectoryPreparation(ctx, a.Logger, devicePath, started, snapshot.report, "LTFS read directory preparation")
	if observeErr == nil && geometry.Complete() {
		snapshot.endpoints = append([]tape.WrapEndpoint(nil), geometry.Endpoints...)
		snapshot.source = geometry.Source
	}

	// Close the raw owner even after a failed observation; no mount may overlap its commands or cleanup.
	if err := errors.Join(observeErr, handle.Close(ctx, prepared)); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// prepareReadOrder derives the Session's read order from the mounted LTFS's facts and the pre-mount
// observation, and publishes its prepared-read record.
func (s *ltfsReadSession) prepareReadOrder(ctx context.Context, snapshot *ltfsReadSnapshot) error {
	// Construction always leaves the native path available; only cancellation interrupts optional facts.
	s.readOrder = &ltfsSessionReadOrder{reason: snapshot.reason}
	s.readOrder.valid.Store(true)
	requested := snapshot.settings.ReadOrder
	record := newPreparedRead(s.attempt, s.device, s.Descriptor, requested, "Initial access is unknown; every route retains the same first file")
	s.readOrder.record = record
	optimization := record.value
	parameterReason := ""
	defer func() {
		// A configured set that does not apply stays visible beside the read-order reason.
		optimization.ApplicabilityReason = s.readOrder.reason
		if parameterReason != "" {
			optimization.ApplicabilityReason = strings.TrimSuffix(parameterReason+"; "+s.readOrder.reason, "; ")
		}
		record.publish(ctx, "LTFS read order", optimization.ApplicabilityReason)
	}()
	if snapshot.reason != "" {
		return nil
	}
	read := func(name string, limit int) ([]byte, error) {
		return mountedLTFSAttribute(s.Root, name, limit)
	}
	facts, err := readLTFSReadFacts(ctx, read)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.readOrder.reason = err.Error()
		return nil
	}

	// Model timing uses the volume's block size; no LTFS file latency is fabricated.
	parameters, source, reason := snapshot.settings.ReadParameters(snapshot.report)
	optimization.ParametersSource, optimization.ParametersReference = source, parameters.GetSourceReference()
	if parameters == nil {
		s.readOrder.reason = reason
		return nil
	}
	parameterReason = reason
	plan, err := planLTFSReadOrder(ctx, ltfsReadOrderInput{
		Facts: facts, Parameters: parameters, Endpoints: snapshot.endpoints, Source: snapshot.source,
		Read: read, Valid: s.readOrder.valid.Load, Floor: snapshot.settings.MinimumGain,
		PlanningBudget: snapshot.settings.PlanningBudget,
	})
	optimization.PositionSource = plan.PositionSource
	s.readOrder.provider, s.readOrder.reason = plan.Provider, plan.Reason
	if plan.Provider != nil {
		optimization.EffectiveOrder = entity.TapeReadOrder_TAPE_READ_ORDER_AUTO.String()
		optimization.CoverageDetail = plan.Coverage
	}
	return err
}

// ReadOrder returns the provider that prices the Session's read order, or the reason it has none.
func (s *ltfsReadSession) ReadOrder(ctx context.Context) (ReadOrderProvider, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if s.readOrder == nil {
		return nil, "LOGICAL read order selected", nil
	}
	if !s.readOrder.valid.Load() {
		return nil, "LTFS read Session has finalized", nil
	}
	return s.readOrder.provider, s.readOrder.reason, nil
}

// ReadOrderPlanned records the effective order once the planner or its fallback has settled.
func (s *ltfsReadSession) ReadOrderPlanned(order entity.TapeReadOrder, reason string) {
	if s.readOrder != nil && s.readOrder.record != nil {
		s.readOrder.record.planned(order, reason)
	}
}

// Finalize unmounts the Tape and returns the Index LTFS captured at unmount, which a Scan reads for
// its extents. LTFS writes it only then, and a mount script without capture_index leaves none, so
// nothing waits for it. An Index that cannot be examined fails only when consumed.
func (s *ltfsReadSession) Finalize(ctx context.Context, _ error) (FinalInventory, error) {
	// Identity was validated before mounting and the attempt still owns the drive.
	// Re-running ReadInfo would issue mt load while LTFS is using that cartridge.
	defer s.recycleKey()
	if s.readOrder != nil {
		s.readOrder.valid.Store(false)
	}
	if err := errors.Join(s.closeObjects(), s.tape.Unmount(ctx, s.Root, s.tapeDir)); err != nil {
		return nil, err
	}
	return s.capturedIndex(), nil
}

// WalkInventory lists the mounted LTFS as a Volume is listed. The start LTFS reports for each file
// orders the read, and no entry carries extents: a Scan loads them after unmount from the Index LTFS
// captures, as Archive does. A file whose start cannot be read, as Restore finds for the same copy,
// fails alone and is reported with that error; only an unavailable read ends the walk. A compressed
// copy reports its uncompressed size, its algorithm and its stored size. A copy packed in a data object
// is ordered by its place there.
func (s *ltfsReadSession) WalkInventory(ctx context.Context, content func(read int), yield func(*InventoryEntry) error) error {
	return s.MountedFiles.WalkInventory(ctx, content, func(entry *InventoryEntry) error {
		if entry.Err != nil || s.member {
			return yield(entry)
		}
		order, err := ltfsStartOrder(filepath.Join(s.Root, filepath.FromSlash(entry.Path)))
		if IsReadUnavailable(err) {
			return err
		}
		if err != nil {
			entry.Err = err
			return yield(entry)
		}
		if entry.Storage == nil {
			entry.Storage = &entity.StoragePosition{}
		}
		entry.Storage.Order = order
		return yield(entry)
	})
}

// capturedIndex is the Index LTFS captured at unmount, nil when it left none.
func (s *ltfsReadSession) capturedIndex() FinalInventory {
	barcode := s.Descriptor.Identity
	indexPath := filepath.Join(s.tapeDir, barcode+".schema")
	info, err := os.Stat(indexPath)
	if errors.Is(err, os.ErrNotExist) || err == nil && info.Size() == 0 {
		return nil
	}
	if err != nil {
		err = fmt.Errorf("stat final LTFS index failed, barcode=%q, %w", barcode, err)
		return func(context.Context, func(*CompletedFile) error) error { return err }
	}
	return capturedIndex(indexPath, barcode)
}

// OrderKey orders a copy whose record has no extents by the start the mounted LTFS reports for it.
func (s *ltfsReadSession) OrderKey(request ReadRequest) ([]byte, error) {
	filename, err := ResolveSourcePath(s.Root, request.Path)
	if err != nil {
		return nil, err
	}
	return ltfsStartOrder(filename)
}

var _ WriteSession = (*ltfsWriteSession)(nil)

type ltfsWriteSession struct {
	FileWriter
	MountedFiles
	tape       *device.Tape
	barcode    string
	tapeDir    string
	indexPath  string
	recycleKey func()
	reporter   *ltfsWriteReporter
}

// ltfsMedia is what an LTFS write needs to run its scripts: the Media, the file of its key and the step
// between Encrypt and Mount, which runs the format script of a FORMAT and does nothing for an APPEND.
type ltfsMedia struct {
	media   *Descriptor
	keyPath string
	recycle func()
	format  func(ctx context.Context, tapeDir string) error
}

// OpenWrite prepares an LTFS FORMAT or APPEND; the Attempt's Compression, when set, stores each file
// its rule suffixes as a compressed copy, and nil writes every file as is. In order, it holds the
// drive, decides FORMAT or APPEND eligibility from the record of the barcode, lets a FORMAT check the
// leased drive's passive report for LTFS support, then identifies the cartridge and rejects a
// different loaded Tape, all before any script runs, so a drive that cannot do LTFS is refused without
// identifying or loading anything.
func (b *ltfsBackend) OpenWrite(ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget) (WriteSession, error) {
	target, stored, err := holdTapeWrite(ctx, a, b.tapes, target, AdmitTapeWrite)
	if err != nil {
		return nil, err
	}
	handle := b.tapes.Open(a.Leases, target.GetDevice(), a.Logger)

	// The Mode chooses the whole path once.
	if target.GetMode() == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		if err := handle.SupportsLTFS(ctx); err != nil {
			return nil, err
		}
		identified, err := identifyTapeWrite(ctx, a, b.tapes, target)
		if err != nil {
			return nil, err
		}
		return b.mountWrite(ctx, a, handle, target, func() (*ltfsMedia, error) { return b.formatMedia(handle, target, identified) })
	}

	// The record is read again under the lease: an APPEND still needs an LTFS record.
	if stored.Profile.GetTape().FormatName() != entity.TapeFormatLTFSV1 {
		return nil, usertext.With(fmt.Errorf("APPEND format differs from the immutable Tape profile"), "APPEND uses the format that is on this Tape. Select that format.")
	}
	if _, err := identifyTapeWrite(ctx, a, b.tapes, target); err != nil {
		return nil, err
	}
	return b.mountWrite(ctx, a, handle, target, func() (*ltfsMedia, error) { return b.appendMedia(target, stored) })
}

// mountWrite runs the scripts of a write on the identified cartridge and mounts it. prepare gives the
// Media and key of the mode, after a failure unloads the matching cartridge.
func (b *ltfsBackend) mountWrite(
	ctx context.Context, a *Attempt, handle *device.Tape, target *entity.ArchiveMediaTarget, prepare func() (*ltfsMedia, error),
) (result WriteSession, returnErr error) {
	barcode := target.GetIdentity()

	// A failure before the mount script runs unloads the matching cartridge, as failed tar work does.
	mounting := false
	defer func() {
		if result == nil && !mounting {
			returnErr = unloadAfterFailure(ctx, handle, returnErr)
		}
	}()

	// Create the FORMAT Media or restore the admitted APPEND Media's encryption key.
	pending, err := prepare()
	if err != nil {
		return nil, err
	}
	defer func() {
		if result == nil {
			pending.recycle()
		}
	}()
	capabilities, err := CapabilitiesForProfile(pending.media.Profile)
	if err != nil {
		return nil, err
	}
	tapeDir, err := a.TapeDir(ctx, barcode)
	if err != nil {
		return nil, err
	}
	indexPath := filepath.Join(tapeDir, barcode+".schema")
	if err := os.Remove(indexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale LTFS index failed, barcode=%q, %w", barcode, err)
	}

	// Configure, optionally format, and mount the physical Tape.
	if err := handle.Encrypt(ctx, pending.keyPath, barcode, pending.media.Name, tapeDir); err != nil {
		return nil, err
	}
	if err := pending.format(ctx, tapeDir); err != nil {
		return nil, err
	}
	mounting = true
	mountPoint, err := handle.Mount(ctx, tapeDir)
	if err != nil {
		return nil, err
	}
	var reporter *ltfsWriteReporter
	defer func() {
		if result == nil {
			reporter.report()
			returnErr = errors.Join(returnErr, handle.Unmount(context.WithoutCancel(ctx), mountPoint, tapeDir))
		}
	}()

	// Discard the mount-time snapshot so only the post-unmount Index can satisfy finalization.
	if err := os.Remove(indexPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove mounted LTFS index failed, barcode=%q, %w", barcode, err)
	}

	// Transfer only the physical Session resources; the attempt still owns its device lease. A member writes its
	// parity before it has a Session, so a failure there ends a write too.
	reporter = newLTFSWriteReporter(a, handle, mountPoint)
	if a.Series != nil {
		return b.openSeriesWrite(ctx, a, handle, pending, reporter, mountPoint, tapeDir, indexPath)
	}
	session := &ltfsWriteSession{
		FileWriter: FileWriter{
			sessionInfo: sessionInfo{Descriptor: pending.media, Caps: capabilities},
			Compression: a.Compression, Namer: PathNamer{Reserved: entity.SeriesDirectory},
		},
		MountedFiles: MountedFiles{Root: mountPoint},
		tape:         handle, barcode: barcode, tapeDir: tapeDir, indexPath: indexPath,
		recycleKey: pending.recycle, reporter: reporter,
	}
	session.Namer.Existing = ExistingPath(mountPoint, a.RecordedPaths(ctx, pending.media))
	return session, nil
}

// openSeriesWrite prepares a member write on the mounted Tape. What LTFS took is safe only once the Tape
// is unmounted and its captured Index lists it, so a new member is recorded then, and the data object is
// as long as the Index says.
func (b *ltfsBackend) openSeriesWrite(
	ctx context.Context, a *Attempt, handle *device.Tape, pending *ltfsMedia, reporter *ltfsWriteReporter, mountPoint, tapeDir, indexPath string,
) (WriteSession, error) {
	_, available, err := filesystemCapacity(mountPoint)
	if err != nil {
		return nil, err
	}
	files, err := newSeriesFiles(mountPoint, false, available, func(context.Context) (*tape.CapacitySample, error) {
		_, available, err := filesystemCapacity(mountPoint)
		return capacitySample(available), err
	})
	if err != nil {
		return nil, err
	}
	session, places, err := openFileSeries(ctx, a, pending.media, files, false, a.RecordedPaths(ctx, pending.media), func(ctx context.Context) error {
		defer pending.recycle()
		reporter.report()
		return handle.Unmount(ctx, mountPoint, tapeDir)
	})
	if err != nil {
		return nil, err
	}
	session.settle = func(ctx context.Context, _ error, result *WriteResult, accepted uint64) (uint64, error) {
		// Read the length of every object the Index lists.
		if err := waitForTapeIndex(ctx, indexPath); err != nil {
			return 0, fmt.Errorf("wait for final LTFS index failed, barcode=%q, %w", pending.media.Identity, err)
		}
		lengths := make(map[string]uint64)
		if err := capturedIndex(indexPath, pending.media.Identity)(ctx, func(file *CompletedFile) error {
			if strings.HasPrefix(file.Path, entity.SeriesDirectory+"/") {
				lengths[file.Path] = uint64(file.Size)
			}
			return nil
		}); err != nil {
			return 0, err
		}

		// A new member needs its whole parity area, whatever became of its data.
		for _, object := range files.parity {
			if length, listed := lengths[object.path]; !listed || length != object.written {
				return 0, fmt.Errorf("the final LTFS index does not hold object %q whole, listed=%t length=%d written=%d",
					object.path, listed, length, object.written)
			}
		}
		if result.Media, err = a.register(ctx, result.Media, places); err != nil {
			return 0, err
		}
		return min(accepted, lengths[session.object.Place().GetPath()]), nil
	}
	return session, nil
}

// formatMedia creates the Media of a FORMAT and its key, and the step that formats the cartridge.
func (b *ltfsBackend) formatMedia(handle *device.Tape, target *entity.ArchiveMediaTarget, identified *device.Identification) (*ltfsMedia, error) {
	encryption, keyPath, recycleKey, err := b.tapes.NewKey()
	if err != nil {
		return nil, fmt.Errorf("create Tape encryption key failed, %w", err)
	}
	media := newTapeDescriptor(target, identified, nil, encryption)
	return &ltfsMedia{media: media, keyPath: keyPath, recycle: recycleKey, format: func(ctx context.Context, tapeDir string) error {
		return handle.Format(ctx, media.Identity, media.Name, tapeDir)
	}}, nil
}

// appendMedia takes the registered Media of an APPEND and restores its key.
func (b *ltfsBackend) appendMedia(target *entity.ArchiveMediaTarget, stored *Descriptor) (*ltfsMedia, error) {
	keyPath, recycleKey, err := b.tapes.RestoreKey(stored.Profile.GetTape().GetEncryptionKey())
	if err != nil {
		return nil, fmt.Errorf("restore append Tape key failed, barcode=%q, %w", target.GetIdentity(), err)
	}
	return &ltfsMedia{media: stored, keyPath: keyPath, recycle: recycleKey, format: func(context.Context, string) error { return nil }}, nil
}

func (s *ltfsWriteSession) Target(relative string, size int64) (TargetRef, error) {
	// Reject unsafe archive paths before resolving the Media path.
	admission, err := s.Admit(relative, size)
	if err != nil {
		return TargetRef{}, err
	}
	// Expose the native target separately from the manifest-relative identifier.
	mediaPath, err := s.Name(admission)
	if err != nil {
		return TargetRef{}, err
	}
	filename, err := resolveTargetPath(s.Root, mediaPath)
	if err != nil {
		return TargetRef{}, err
	}
	return TargetRef{Path: filename, MediaPath: mediaPath, Encoding: s.UntrackedEncoding(admission)}, nil
}

func (s *ltfsWriteSession) Finalize(ctx context.Context, cause error) (*WriteResult, error) {
	// Establish the physical durability boundary before consulting any captured Index.
	defer s.recycleKey()
	s.reporter.report()
	if err := s.tape.Unmount(ctx, s.Root, s.tapeDir); err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}

	// Expose the post-unmount Index as a bounded physical source; Archive owns reconciliation.
	inventory, err := s.finalInventory(ctx)
	if err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}
	// A full Tape leaves the files the final Index does not confirm pending, not failed.
	result := &WriteResult{Media: s.Descriptor, Inventory: inventory}
	if IsTargetNoSpace(cause) {
		result.Stop = ErrTargetNoSpace
	}
	return result, nil
}

func (s *ltfsWriteSession) finalInventory(ctx context.Context) (FinalInventory, error) {
	// The returned callback opens the captured Index for each consumption.
	if err := waitForTapeIndex(ctx, s.indexPath); err != nil {
		return nil, fmt.Errorf("wait for final LTFS index failed, barcode=%q, %w", s.barcode, err)
	}

	return capturedIndex(s.indexPath, s.barcode), nil
}

// capturedIndex walks the files of the Index LTFS captured at unmount. Each consumption owns its own
// handle, including parser and callback failures.
func capturedIndex(indexPath, barcode string) FinalInventory {
	return func(ctx context.Context, yield func(*CompletedFile) error) (returnErr error) {
		file, err := os.Open(indexPath)
		if err != nil {
			return fmt.Errorf("open final LTFS index failed, barcode=%q, %w", barcode, err)
		}
		defer func() {
			if err := file.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close final LTFS index failed, barcode=%q, %w", barcode, err))
			}
		}()
		return ParseLTFSIndex(ctx, file, func(entry *LTFSIndexEntry) error {
			return yield(&CompletedFile{Path: entry.Path, Size: entry.Size, Storage: entry.Storage})
		})
	}
}

func waitForTapeIndex(ctx context.Context, filename string) error {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		info, err := os.Stat(filename)
		if err == nil {
			if info.Size() > 0 {
				return nil
			}
			lastErr = fmt.Errorf("LTFS index is empty, path=%q", filename)
		} else {
			lastErr = err
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), lastErr)
		case <-timer.C:
			return lastErr
		case <-ticker.C:
		}
	}
}
