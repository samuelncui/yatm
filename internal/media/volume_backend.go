package media

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/usertext"
)

// A Volume on a Hard disk is mounted by the Script group's scripts for one Job attempt.

// volumeBackend is the Backend of a Volume on a Hard disk. It composes the leased device.HardDisk
// with the mounted-files helpers.
type volumeBackend struct {
	disks *device.HardDisks
	// xattrProbe checks the mounted filesystem for user extended attributes; a test sets its own to model
	// a filesystem without them.
	xattrProbe func(root string) error
	// capacity reads the size of the mounted filesystem and what a write may plan on it; a test sets its own.
	capacity func(root string) (total, writable int64, err error)
}

func newVolumeBackend(disks *device.HardDisks) *volumeBackend {
	return &volumeBackend{disks: disks, xattrProbe: probeUserXattr, capacity: writableCapacity}
}

var _ Backend = (*volumeBackend)(nil)

// volumeCapabilities maps the Volume's sequential-write fact onto runtime access behavior.
func volumeCapabilities(sequentialWrite bool) Capabilities {
	if sequentialWrite {
		return Capabilities{Read: AccessConcurrentRandom, Write: AccessSequential, Mutable: true, SignatureCache: true}
	}
	return Capabilities{Read: AccessConcurrentRandom, Write: AccessConcurrentRandom, Mutable: true, SignatureCache: true}
}

// volumeDiskRequest is what one attempt asks of a Hard disk.
type volumeDiskRequest struct {
	Device string
	// ScriptGroup names the group; empty takes the one recommended for the disk's type.
	ScriptGroup string
	// ExpectedIdentity, when set, is the filesystem UUID the disk must report.
	ExpectedIdentity string
	// Format erases the disk and gives it a new filesystem named Label before it is mounted.
	Format bool
	Label  string
}

// volumeDisk is a Hard disk mounted for one Media session.
type volumeDisk struct {
	disk *device.HardDisk
	// root is the canonical directory the Volume's files are under.
	root string
	// userXattr reports that the filesystem keeps user extended attributes.
	userXattr bool
}

// Describe is the profile of a disk without a record: its serial number, type, label and whether it
// writes sequentially. A Volume takes no profile from the user.
func (*volumeBackend) Describe(identified *device.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error) {
	return identified.Describe(entity.NewVolumeProfile("", identified.SequentialWrite)), nil
}

// OpenRead mounts the disk of the selected Media, whose identity the disk must report. On a filesystem
// without user extended attributes it offers no signature cache.
func (v *volumeBackend) OpenRead(
	ctx context.Context, a *Attempt, target *entity.ReadMediaTarget, media *Descriptor, identified *device.Identification,
) (ReadSession, error) {
	capabilities, err := CapabilitiesForProfile(media.Profile)
	if err != nil {
		return nil, err
	}
	opened, err := v.openDisk(ctx, a, volumeDiskRequest{Device: target.Device, ScriptGroup: target.ScriptGroup, ExpectedIdentity: media.Identity}, identified)
	if err != nil {
		return nil, err
	}

	// Without user extended attributes the signature cache cannot be read or refreshed.
	capabilities.SignatureCache = capabilities.SignatureCache && opened.userXattr

	// The session's Media carries the size of the mounted filesystem, as a new record's capacity.
	total, _, err := filesystemCapacity(opened.root)
	files := MountedFiles{}
	if err == nil {
		files, capabilities, err = openMountedFiles(ctx, opened.root, media, capabilities)
	}
	if err != nil {
		return nil, errors.Join(err, opened.disk.Unmount(context.WithoutCancel(ctx)))
	}
	return &volumeReadSession{
		sessionInfo:  sessionInfo{Descriptor: media.WithCapacity(total), Caps: capabilities},
		MountedFiles: files,
		disk:         opened,
	}, nil
}

// OpenWrite mounts the disk, formatting it first for FORMAT, and prepares the write. A disk whose
// filesystem has a Library record is appended to as that Volume; otherwise publication creates the
// record, as for a new Tape. FORMAT has no record to resolve: the Session lists the disk's signatures,
// erases it and takes the new identity. A disk without a record is described by what identification
// reported and named by the target, or by its identity. On a filesystem without user extended
// attributes every copy is written as is and no signature cache is kept.
func (v *volumeBackend) OpenWrite(
	ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget,
) (_ WriteSession, returnErr error) {
	// Hold the disk, then identify it under the lease.
	if err := a.AcquireDevice(ctx, func(ctx context.Context, onWait func()) error {
		return v.disks.Acquire(ctx, a.Leases, target.Device, onWait)
	}); err != nil {
		return nil, err
	}
	identified, err := v.disks.Identify(ctx, a.Leases, target.Device, a.Logger)
	if err != nil {
		return nil, err
	}

	// FORMAT erases the disk, so it has no record to resolve; otherwise the filesystem's record, if any.
	request := volumeDiskRequest{Device: target.Device, ScriptGroup: target.ScriptGroup, ExpectedIdentity: target.Identity}
	var media *Descriptor
	if target.Mode == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT {
		request.Format, request.Label = true, target.Name
	} else {
		if identified.Identity == "" {
			return nil, usertext.With(fmt.Errorf("Volume disk has no filesystem to mount, device=%q", target.Device), "This disk has no filesystem. Select FORMAT, or load the correct disk.")
		}
		if media, err = a.Media(ctx, identified.Identity); err != nil {
			return nil, err
		}
	}
	if err := a.checkSeries(ctx, request.Format, media); err != nil {
		return nil, err
	}

	// Mount the disk; any failure below unmounts it.
	opened, err := v.openDisk(ctx, a, request, identified)
	if err != nil {
		return nil, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, opened.disk.Unmount(context.WithoutCancel(ctx)))
		}
	}()

	// Describe the Media: a recorded one keeps its profile and capabilities.
	identified = opened.disk.Identification()
	described, err := v.Describe(identified, nil)
	if err != nil {
		return nil, err
	}
	profile := described
	if media != nil {
		profile = media.Profile
	}
	capabilities, err := CapabilitiesForProfile(profile)
	if err != nil {
		return nil, err
	}
	compression := a.Compression
	if !opened.userXattr {
		compression, capabilities.SignatureCache = nil, false
	}

	// Prepare the write below the mount root.
	total, available, err := v.capacity(opened.root)
	if err != nil {
		return nil, err
	}
	if media == nil {
		name := target.Name
		if name == "" {
			name = identified.DefaultName()
		}
		media = &Descriptor{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identified.Identity, Name: name,
			Profile: described, CreateTime: time.Now(), CapacityBytes: total,
		}
	}
	if a.Series != nil {
		return v.openSeriesWrite(ctx, a, opened, media, available)
	}
	session := &volumeWriteSession{
		FileWriter: FileWriter{sessionInfo: sessionInfo{Descriptor: media, Caps: capabilities}, Compression: compression, Namer: PathNamer{Reserved: entity.SeriesDirectory}},
		disk:       opened, available: available,
	}
	session.Namer.Existing = ExistingPath(opened.root, a.RecordedPaths(ctx, media))
	return session, nil
}

// openSeriesWrite prepares a member write on the mounted disk. Each file is synced before it takes its
// path, so a new member is recorded before its data.
func (v *volumeBackend) openSeriesWrite(ctx context.Context, a *Attempt, opened *volumeDisk, media *Descriptor, available int64) (WriteSession, error) {
	files, err := newSeriesFiles(opened.root, true, available, nil)
	if err != nil {
		return nil, err
	}
	session, _, err := openFileSeries(ctx, a, media, files, true, a.RecordedPaths(ctx, media), func(ctx context.Context) error {
		return opened.disk.Unmount(context.WithoutCancel(ctx))
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

// openDisk leases the Hard disk the attempt identified with the Script group it needs, holds the
// identity it reports, formats the disk when asked and mounts it, so the caller has only to read or
// write below root. Any failure leaves the disk unmounted, or retained as unavailable when it cannot be
// unmounted.
func (v *volumeBackend) openDisk(ctx context.Context, a *Attempt, request volumeDiskRequest, identified *device.Identification) (_ *volumeDisk, returnErr error) {
	device := request.Device

	// A disk that is not the expected Volume is refused before the identity lease, the leftover unmount
	// and the mount script. Admission has already refused a disk without an identity.
	if !request.Format && request.ExpectedIdentity != "" {
		if err := checkIdentity(identified.Identity, request.ExpectedIdentity); err != nil {
			return nil, fmt.Errorf("%w, device=%q", err, device)
		}
	}
	hard, err := v.disks.Open(a.Leases, identified, device, request.ScriptGroup, request.Format, a.Logger)
	if err != nil {
		return nil, err
	}

	// The identity names the mount point, so two disks with one filesystem UUID never share it.
	if err := holdVolumeIdentity(ctx, a, hard); err != nil {
		return nil, err
	}

	// Only a leftover mount of this disk's own may be cleared; any other mount is the user's.
	if err := hard.RecoverMount(ctx); err != nil {
		return nil, err
	}

	if request.Format {
		if err := formatVolumeDisk(ctx, a, hard, device, request.Label); err != nil {
			return nil, err
		}
		if err := holdVolumeIdentity(ctx, a, hard); err != nil {
			return nil, err
		}
	}

	root, err := hard.Mount(ctx)
	if err != nil {
		return nil, err
	}
	opened := &volumeDisk{disk: hard, root: root}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, opened.disk.Unmount(context.WithoutCancel(ctx)))
		}
	}()
	if opened.userXattr, err = v.probeXattr(a, opened.root); err != nil {
		return nil, err
	}
	return opened, nil
}

// holdVolumeIdentity holds the lease of the identity the disk reports until the attempt ends; the same
// key guards a marker Volume of that identity. A disk without a filesystem has none.
func holdVolumeIdentity(ctx context.Context, a *Attempt, hard *device.HardDisk) error {
	if hard.Identification().Identity == "" {
		return nil
	}
	return a.AcquireDevice(ctx, func(ctx context.Context, onWait func()) error {
		return hard.HoldIdentity(ctx, onWait)
	})
}

// probeXattr reports whether the mounted filesystem keeps user extended attributes, which a
// compressed copy and the signature cache need. Only "not supported" is an answer; any other error
// fails the session.
func (v *volumeBackend) probeXattr(a *Attempt, root string) (bool, error) {
	err := v.xattrProbe(root)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EOPNOTSUPP):
		a.Logger.Warnf("the Volume filesystem keeps no user extended attributes, so every file is written as is and no signature cache is kept, root=%q", root)
		return false, nil
	}
	return false, fmt.Errorf("probe Volume extended attributes failed, root=%q, %w", root, err)
}

// formatVolumeDisk erases the disk with the group's format script and takes its new filesystem. It
// refuses storage that is another system's member, and a disk whose filesystem is a registered Volume;
// the script wipes the old signatures itself.
func formatVolumeDisk(ctx context.Context, a *Attempt, hard *device.HardDisk, device, label string) error {
	signatures, err := hard.Signatures(ctx)
	if err != nil {
		return fmt.Errorf("list the disk's existing data failed, device=%q, %w", device, err)
	}

	// Everything the disk holds is reported first, then storage that must not be erased and registered Volumes refuse.
	identities := []string{hard.Identification().Identity}
	for _, signature := range signatures {
		a.Logger.Infof("the format will erase existing data, device=%q on=%q type=%q uuid=%q label=%q offset=%q",
			device, signature.Device, signature.Type, signature.UUID, signature.Label, signature.Offset)
		identities = append(identities, signature.UUID)
	}
	for _, signature := range signatures {
		if strings.HasSuffix(signature.Type, "_member") || signature.Type == "crypto_LUKS" {
			return usertext.With(fmt.Errorf("the disk holds another system's data and is not formatted, device=%q on=%q type=%q", device, signature.Device, signature.Type), "This disk holds other data, so YATM did not format it. Use a different disk.")
		}
	}
	for _, identity := range identities {
		if identity == "" {
			continue
		}
		registered, err := a.Media(ctx, identity)
		if err != nil {
			return err
		}
		if registered != nil {
			return usertext.With(fmt.Errorf("the disk holds a registered Volume and is not formatted; delete its Media metadata first, device=%q identity=%q", device, identity), "This disk holds a Volume of the Library. To erase it, first remove its Media.")
		}
	}

	// The disk's new filesystem names the Volume; a format that left none failed.
	formatted, err := hard.Format(ctx, label)
	if err != nil {
		return err
	}
	if formatted.Identity == "" {
		return fmt.Errorf("the formatted disk reports no filesystem, device=%q", device)
	}

	// A script that sets the UUID itself may give the disk one a registered Volume already has.
	registered, err := a.Media(ctx, formatted.Identity)
	if err != nil {
		return err
	}
	if registered != nil {
		return fmt.Errorf("the formatted disk reports the identity of a registered Volume, so it is not mounted, device=%q identity=%q", device, formatted.Identity)
	}
	a.Logger.Infof("Volume disk formatted, device=%q identity=%q", device, formatted.Identity)
	return nil
}

var _ ReadSession = (*volumeReadSession)(nil)

// volumeReadSession reads a mounted Hard disk and unmounts it when it ends.
type volumeReadSession struct {
	sessionInfo
	MountedFiles
	RandomAccessOrder
	disk *volumeDisk
}

// Finalize unmounts the disk; the attempt identified it once and asks it nothing more.
func (s *volumeReadSession) Finalize(ctx context.Context, _ error) (FinalInventory, error) {
	return nil, errors.Join(s.closeObjects(), s.disk.disk.Unmount(context.WithoutCancel(ctx)))
}

var _ WriteSession = (*volumeWriteSession)(nil)

// volumeWriteSession writes a mounted Hard disk and unmounts it when it ends.
type volumeWriteSession struct {
	FileWriter
	disk      *volumeDisk
	available int64
	// planned is the admitted bytes; compressed copies return what they did not use as they close.
	planned atomic.Int64
}

func (s *volumeWriteSession) Target(relative string, size int64) (TargetRef, error) {
	// Admit only a valid frozen item that fits the current planning allowance.
	admission, err := s.Admit(relative, size)
	if err != nil {
		return TargetRef{}, err
	}
	if admission.Reserved > s.available-s.planned.Load() {
		return TargetRef{}, ErrCapacityBoundary
	}
	mediaPath, err := s.Name(admission)
	if err != nil {
		return TargetRef{}, err
	}
	filename, err := resolveTargetPath(s.disk.root, mediaPath)
	if err != nil {
		return TargetRef{}, err
	}

	// Reserve the admitted bytes before exposing the contained filesystem target. The encoder returns
	// the part of the bound its copy did not use once it closes.
	s.planned.Add(admission.Reserved)
	return TargetRef{
		Path: filename, MediaPath: mediaPath,
		Encoding: s.Encoding(admission, func(written int64) { s.planned.Add(written - admission.Reserved) }),
	}, nil
}

// Finalize unmounts the disk. When it cannot, nothing is known to be durable: the result is unusable, no
// file of the write is published and the disk stays retained as unavailable.
func (s *volumeWriteSession) Finalize(ctx context.Context, _ error) (*WriteResult, error) {
	if err := s.disk.disk.Unmount(context.WithoutCancel(ctx)); err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}
	return &WriteResult{Media: s.Descriptor}, nil
}
