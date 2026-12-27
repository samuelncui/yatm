package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	discmedia "github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

const (
	// discBlock is the ISO 9660 logical block; every file and directory extent starts on one.
	discBlock int64 = 2048
	// discFixedOverhead covers the system area, volume descriptors, path tables, both root
	// directories and xorriso's default 300 KiB padding.
	discFixedOverhead int64 = 4 << 20
	// discExtentLimit is the largest single ISO 9660 extent; a larger file takes several records.
	discExtentLimit int64 = 4<<30 - discBlock
)

// discBackend is the Backend of an optical Disc. It composes the leased device.Disc with the staging
// and capacity planning of a burn.
type discBackend struct {
	discs *device.Discs
}

var _ Backend = (*discBackend)(nil)

// Describe is the profile of a disc without a record: the type, serial number and label it reports.
// A Disc takes no profile from the user.
func (*discBackend) Describe(identified *device.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error) {
	return identified.Describe(entity.NewDiscProfile("")), nil
}

// newDiscName is the name and burned label a burn gives its new Disc: the requested name, else
// the Disc info script's suggested name when it is a valid label, else the burn UUID.
func newDiscName(name string, identified *device.Identification, uuid string) string {
	switch {
	case name != "":
		return name
	case identified.Name != "" && discmedia.ValidateLabel(identified.Name) == nil:
		return identified.Name
	default:
		return uuid
	}
}

var _ ReadSession = (*discReadSession)(nil)

type discReadSession struct {
	sessionInfo
	MountedFiles
	RandomAccessOrder
	disc *device.Disc
}

// OpenRead mounts the identified disc, whose UUID must be the selected Media's identity before any
// script runs. Admission leased the configured drive; the active attempt owns the lease through
// settlement.
func (d *discBackend) OpenRead(
	ctx context.Context, a *Attempt, target *entity.ReadMediaTarget, media *Descriptor, identified *device.Identification,
) (ReadSession, error) {
	devicePath := target.GetDevice()
	if err := checkIdentity(identified.Identity, media.Identity); err != nil {
		return nil, err
	}
	capabilities, err := CapabilitiesForProfile(media.Profile)
	if err != nil {
		return nil, err
	}

	handle := d.discs.Open(a.Leases, devicePath, a.Logger)
	mountPoint, err := handle.Mount(ctx, identified.Format)
	if err != nil {
		return nil, err
	}
	files, capabilities, err := openMountedFiles(ctx, mountPoint, media, capabilities)
	if err != nil {
		return nil, errors.Join(err, handle.Unmount(context.WithoutCancel(ctx), mountPoint))
	}
	return &discReadSession{
		sessionInfo: sessionInfo{Descriptor: media.WithCapacity(identified.Capacity()), Caps: capabilities}, MountedFiles: files,
		disc: handle,
	}, nil
}

// Finalize unmounts the disc. The attempt identified it once, so it asks the drive nothing more.
func (s *discReadSession) Finalize(ctx context.Context, _ error) (FinalInventory, error) {
	return nil, errors.Join(s.closeObjects(), s.disc.Unmount(ctx, s.Root))
}

var _ WriteSession = (*discWriteSession)(nil)

// discWriteSession plans one burn. A copy stored as is is read from its original when the burn
// runs; only a compressed copy is written to the staging directory first, because the burn needs
// every file's size before it writes the directory. Staged copies live under the staging directory's
// files directory, and the burn's path list beside it, so no Library folder name can meet the list.
type discWriteSession struct {
	// FileWriter's Reserved tracks the compressed copies that reserved the codec's bound and have not
	// returned what they did not use; the Archive waits on it before it stops at a full disc.
	FileWriter
	logger   *logrus.Logger
	device   string
	disc     *device.Disc
	readBack bool
	staging  *resource.TemporaryDirectory
	// files is the staging directory's root of the staged copies, by Media path.
	files string

	mu               sync.Mutex
	discAvailable    int64
	discPlanned      int64
	stagingAvailable int64
	stagingPlanned   int64
	directories      map[string]struct{}
	// copies maps the Media path of each accepted copy to the file the burn reads for it.
	copies map[string]string
}

// OpenWrite checks that the identified disc is blank, fixes the new Disc's UUID, which is the identity
// the burn asks for, and its name, which is its volume label, and admits files until either the disc
// or, for compressed copies, the staging filesystem is full; Finalize burns them in one session. The
// burn time to the hundredth of a second becomes the UUID, and a Disc without a name takes it as its
// name and label. The Disc's identity is what the burned disc then reports; the Library's unique
// identity index rejects a UUID already taken.
func (d *discBackend) OpenWrite(
	ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget,
) (_ WriteSession, returnErr error) {
	if err := a.checkSeries(ctx, true, nil); err != nil {
		return nil, err
	}

	// Hold the drive, then identify its disc under the lease.
	devicePath := target.GetDevice()
	if err := a.AcquireDevice(ctx, func(ctx context.Context, onWait func()) error {
		return d.discs.Acquire(ctx, a.Leases, devicePath, onWait)
	}); err != nil {
		return nil, err
	}
	identified, err := d.discs.Identify(ctx, a.Leases, devicePath, a.Logger)
	if err != nil {
		return nil, err
	}

	// A disc that is not blank cannot be burned; YATM leaves it untouched.
	if !identified.Blank {
		return nil, usertext.With(fmt.Errorf("the disc in the Disc device is not blank, device=%q", devicePath), "This disc is not blank. Load a blank disc.")
	}
	if identified.CapacityBytes <= 0 {
		return nil, fmt.Errorf("Disc info is incomplete, device=%q", devicePath)
	}

	// The burn time fixes the new Disc's UUID; a Disc without a name takes the Disc info script's
	// suggested name when it is a valid label, else the UUID, as its name and burned label.
	at := time.Now()
	_, uuid := discmedia.BurnUUID(at)
	name := newDiscName(target.GetName(), identified, uuid)
	media := &Descriptor{
		Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: uuid, Name: name,
		Profile: entity.NewDiscProfile(name), CreateTime: at,
	}

	// The new Disc's capabilities and the drive's handle, then the staging directory for compressed copies.
	capabilities, err := CapabilitiesForProfile(media.Profile)
	if err != nil {
		return nil, err
	}
	handle := d.discs.Open(a.Leases, devicePath, a.Logger)
	staging, err := resource.NewTemporaryDirectory(a.Work, "disc-burn-")
	if err != nil {
		return nil, fmt.Errorf("create Disc staging directory failed, %w", err)
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, staging.Close())
		}
	}()
	_, available, err := writableCapacity(staging.Directory)
	if err != nil {
		return nil, err
	}

	// The engine marks each compressed copy with an extended attribute on its staged file and treats a
	// failed mark as the copy's error, so a work filesystem without them fails the session here.
	files := filepath.Join(staging.Directory, "files")
	if err := os.Mkdir(files, 0o700); err != nil {
		return nil, fmt.Errorf("create Disc staging files directory failed, %w", err)
	}
	if a.Series == nil && a.Compression.enabled() {
		if err := probeDirectoryXattr(files); err != nil {
			return nil, fmt.Errorf(
				"compressed Disc copies need user extended attributes on the work directory %q, which does not support them, %w",
				a.Work, err,
			)
		}
	}

	media.CapacityBytes = identified.CapacityBytes
	session := &discWriteSession{
		FileWriter: FileWriter{sessionInfo: sessionInfo{Descriptor: media, Caps: capabilities}, Compression: a.Compression, Namer: PathNamer{Reserved: entity.SeriesDirectory}},
		logger:     a.Logger, device: devicePath, disc: handle,
		readBack: target.GetReadBack(), staging: staging, files: files,
		discAvailable: identified.CapacityBytes - discFixedOverhead, stagingAvailable: available,
		directories: map[string]struct{}{}, copies: map[string]string{},
	}
	if a.Series != nil {
		return session.openSeriesWrite(ctx, a)
	}
	return session, nil
}

// openSeriesWrite prepares a member write that stages its objects and burns them in Finalize, where a
// new member is recorded after the burn, with read-back only once the burned parity area was read back.
func (s *discWriteSession) openSeriesWrite(ctx context.Context, a *Attempt) (WriteSession, error) {
	// The objects and their directories take whole blocks on the disc, and each object a record per extent.
	const directories = 3
	objects := int64(len(a.Series.Parity)) + 2
	overhead := directories*3*discBlock + objects*2*discBlock + (s.discAvailable/discExtentLimit)*discBlock
	files, err := newSeriesFiles(s.files, false, min(s.discAvailable-overhead, s.stagingAvailable), nil)
	if err != nil {
		return nil, err
	}
	media := s.Descriptor
	session, places, err := openFileSeries(ctx, a, media, files, false, nil, func(context.Context) error { return nil })
	if err != nil {
		return nil, err
	}
	session.settle = func(ctx context.Context, cause error, result *WriteResult, accepted uint64) (uint64, error) {
		// Only the objects that ended are burned; a data object without a file is gone from the staging.
		for _, object := range files.parity {
			s.accept(object.path, filepath.Join(s.files, object.path))
		}
		if accepted > 0 {
			path := session.object.Place().GetPath()
			s.accept(path, filepath.Join(s.files, path))
		}
		planned := media.Identity
		burned, err := s.finish(ctx, cause, func(ctx context.Context, written ReadSession) (err error) {
			// The Media header and the record must name the same Disc.
			if s.Descriptor.Identity != planned {
				return fmt.Errorf("the burned Disc reports identity %q, not %q as its Media header says", s.Descriptor.Identity, planned)
			}
			if written != nil {
				for _, place := range places {
					if _, err := CheckParityShard(ctx, written, place, nil); err != nil {
						return fmt.Errorf("read back parity object %q failed, %w", place.GetPath(), err)
					}
				}
			}
			s.Descriptor, err = a.register(ctx, s.Descriptor, places)
			return err
		})
		if err != nil {
			return 0, err
		}
		result.Media, result.ReadBack = burned.Media, burned.ReadBack
		return accepted, nil
	}
	return session, nil
}

func (s *discWriteSession) Target(relative string, size int64) (TargetRef, error) {
	admission, err := s.Admit(relative, size)
	if err != nil {
		return TargetRef{}, err
	}
	reserved := admission.Reserved
	mediaPath, err := s.Name(admission)
	if err != nil {
		return TargetRef{}, err
	}
	var filename string
	if admission.Suffix != "" {
		if filename, err = resolveTargetPath(s.files, mediaPath); err != nil {
			return TargetRef{}, err
		}
	}

	// The disc takes whole blocks for the data, a directory record per extent and the extents of
	// each new directory in both the ISO 9660 and the Joliet tree. Only a compressed copy takes
	// staging space, for its file and the directories above it.
	s.mu.Lock()
	var created []string
	for dir := path.Dir(mediaPath); dir != "."; dir = path.Dir(dir) {
		if _, ok := s.directories[dir]; ok {
			break
		}
		created = append(created, dir)
	}
	discCost := discDataCost(reserved) + int64(len(created))*3*discBlock
	var stagingCost int64
	if admission.Suffix != "" {
		stagingCost = stagingDataCost(reserved) + int64(len(created))*4096
	}
	if discCost > s.discAvailable-s.discPlanned || stagingCost > s.stagingAvailable-s.stagingPlanned {
		s.mu.Unlock()
		// A refused file claims no name: the Archive offers it again once the open copies settle.
		s.Namer.Release(mediaPath)
		return TargetRef{}, ErrCapacityBoundary
	}
	s.discPlanned += discCost
	s.stagingPlanned += stagingCost
	for _, dir := range created {
		s.directories[dir] = struct{}{}
	}
	s.mu.Unlock()

	// A copy stored as is is listed: the engine reads and hashes the original, and the burn reads it again.
	if admission.Suffix == "" {
		return TargetRef{Listed: true, MediaPath: mediaPath, Copied: func(source string) { s.accept(mediaPath, source) }}, nil
	}
	return TargetRef{
		Path: filename, MediaPath: mediaPath, Copied: func(string) { s.accept(mediaPath, filename) },
		Encoding: s.Encoding(admission, func(written int64) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.discPlanned += discDataCost(written) - discDataCost(reserved)
			s.stagingPlanned += stagingDataCost(written) - stagingDataCost(reserved)
		}),
	}, nil
}

// accept records a copy whose result was accepted; the burn reads file for it.
func (s *discWriteSession) accept(mediaPath, file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copies[mediaPath] = file
}

// discDataCost is what a file of size bytes takes on the disc: its whole blocks and one record
// block per extent.
func discDataCost(size int64) int64 {
	return roundUp(size, discBlock) + (1+size/discExtentLimit)*discBlock
}

// stagingDataCost is what a staged file of size bytes takes on the staging filesystem.
func stagingDataCost(size int64) int64 { return roundUp(size, 4096) + 4096 }

// Finalize burns the accepted copies when copying ended normally or at a capacity boundary. Nothing
// counts as written before the burn: any other stop, also one after a file that does not fit was
// refused, a failed burn or a burned disc that reports no identity leaves every copy pending and
// creates no Disc. The burned disc is identified once, and the Disc takes the identity, label and
// format it reports.
func (s *discWriteSession) Finalize(ctx context.Context, copyErr error) (*WriteResult, error) {
	return s.finish(ctx, copyErr, nil)
}

// finish burns the accepted copies. confirm, when set, runs on the burned and identified Disc before
// anything else can count as written: with read-back on the mounted Disc, else with nil.
func (s *discWriteSession) finish(ctx context.Context, copyErr error, confirm func(context.Context, ReadSession) error) (*WriteResult, error) {
	defer func() {
		if err := s.staging.Close(); err != nil {
			s.logger.WithContext(ctx).WithError(err).Warnf("remove Disc staging directory failed, path=%q", s.staging.Directory)
		}
	}()
	if copyErr != nil && !onlyFull(copyErr) {
		return nil, errors.Join(ErrFinalizeUnusable, fmt.Errorf("Disc not burned after the write stopped"))
	}
	if len(s.copies) == 0 {
		return &WriteResult{Media: s.Descriptor}, nil
	}
	if err := s.disc.Burn(ctx, s.staging.Directory, s.pathList(), s.Descriptor.Name, s.Descriptor.CreateTime); err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}

	// Identify the burned disc after the last burn access; it fixes the Disc's identity, label and the
	// format the read-back mounts.
	burned, err := s.disc.Identify(ctx)
	if err == nil && burned.Identity == "" {
		err = fmt.Errorf("the burned disc reports no identity")
	}
	if err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, fmt.Errorf("identify the burned Disc failed, device=%q, %w", s.device, err), s.disc.Release(ctx))
	}
	s.Descriptor.Identity = burned.Identity
	// The record keeps what the burned disc reports; a disc that reports no label keeps the one it was burned with.
	profile := burned.Describe(entity.NewDiscProfile(""))
	if profile.Label == "" {
		profile.Label = s.Descriptor.Profile.GetLabel()
	}
	s.Descriptor.Profile = profile

	// Without read-back the drive is released as a read Session's Finalize does; with read-back,
	// the read-back does it when it ends.
	if !s.readBack {
		if confirm != nil {
			err = confirm(ctx, nil)
		}
		if err := errors.Join(err, s.disc.Release(ctx)); err != nil {
			return nil, errors.Join(ErrFinalizeUnusable, err)
		}
		return &WriteResult{Media: s.Descriptor}, nil
	}

	// Mount the burned disc so the Job can read each file back before anything is published.
	mountPoint, err := s.disc.Mount(ctx, burned.Format)
	if err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}
	readBack := &discReadSession{
		sessionInfo: s.sessionInfo, MountedFiles: MountedFiles{Root: mountPoint, lane: new(objectLane)}, disc: s.disc,
	}
	if confirm != nil {
		readBack.Caps = seriesCapabilities()
		if err := confirm(ctx, readBack); err != nil {
			return nil, errors.Join(ErrFinalizeUnusable, err, readBack.closeObjects(), s.disc.Unmount(context.WithoutCancel(ctx), mountPoint))
		}
		readBack.Descriptor = s.Descriptor
	}
	return &WriteResult{Media: s.Descriptor, ReadBack: readBack}, nil
}

// pathList is the burn's files by the path each takes on the disc.
func (s *discWriteSession) pathList() []discmedia.PathListEntry {
	entries := make([]discmedia.PathListEntry, 0, len(s.copies))
	for mediaPath, file := range s.copies {
		entries = append(entries, discmedia.PathListEntry{DiscPath: mediaPath, Source: file})
	}
	return entries
}

// probeDirectoryXattr checks that files created in directory can carry a user extended attribute.
func probeDirectoryXattr(directory string) error {
	file, err := os.CreateTemp(directory, "xattr-probe-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	return errors.Join(probeUserXattr(name), file.Close())
}

func roundUp(value, unit int64) int64 {
	return (value + unit - 1) / unit * unit
}
