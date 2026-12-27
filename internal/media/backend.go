// Package media defines the shared behavior of archive media backends.
package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
)

var (
	// ErrCapacityBoundary tells a runner to stop before the next file and finalize the current deterministic prefix.
	ErrCapacityBoundary = usertext.With(errors.New("Media capacity boundary reached"), "The next file does not fit on this Media. Load another Media to continue.")
	// ErrTargetNoSpace is the backend-neutral form of a physical target-full error.
	ErrTargetNoSpace = usertext.With(errors.New("Media target has no space"), "The Media is full. Load another Media to continue.")
	// ErrFinalizeUnusable prevents publication when Backend validation cannot establish a durable result.
	ErrFinalizeUnusable = errors.New("Media finalize result is unusable")
	// ErrReadUnavailable identifies a stopped Session lane, not corruption of an unread file.
	ErrReadUnavailable = errors.New("Media read session is unavailable")
)

// IsReadUnavailable reports a read failure that describes the whole device rather than one file.
func IsReadUnavailable(err error) bool {
	return errors.Is(err, syscall.ENODEV) || errors.Is(err, syscall.ENXIO) ||
		errors.Is(err, tape.ErrUncertain) || errors.Is(err, tape.ErrOwnershipUnknown) || errors.Is(err, tape.ErrBusy) ||
		errors.Is(err, ErrReadUnavailable)
}

// IsReadIOError reports an I/O failure: EIO, which cannot tell a bad sector from a lost device, or
// a Tape medium error. Missing files, permission errors and content mismatches are not I/O errors.
func IsReadIOError(err error) bool {
	return errors.Is(err, syscall.EIO) || tape.IsMediumError(err)
}

// IsTargetNoSpace reports whether err identifies a full target or a reached capacity boundary.
func IsTargetNoSpace(err error) bool {
	return errors.Is(err, ErrTargetNoSpace) || errors.Is(err, ErrCapacityBoundary) ||
		errors.Is(err, transfer.ErrTargetNoSpace) || errors.Is(err, syscall.ENOSPC)
}

// IsTargetNameRefused reports a target that refused one file's name: the name is taken, too long,
// not representable or invalid there. The Media itself is still usable.
func IsTargetNameRefused(err error) bool {
	return errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENAMETOOLONG) ||
		errors.Is(err, syscall.EILSEQ) || errors.Is(err, syscall.EINVAL)
}

// Access describes the strongest supported access pattern for one direction.
type Access int

const (
	AccessConcurrentRandom Access = iota
	AccessRandom
	AccessSequential
)

// concurrentFiles is how many files the engine reads or writes at once on concurrent random-access Media.
const concurrentFiles = 8

// Concurrency is how many files the engine reads or writes at once on Media of this access pattern.
func (a Access) Concurrency() int {
	if a == AccessConcurrentRandom {
		return concurrentFiles
	}
	return 1
}

// Capabilities describes one prepared Media session. CapabilitiesForProfile is their one source.
type Capabilities struct {
	Read  Access
	Write Access
	// Mutable reports that recorded content can change in place, so a changed or vanished copy may
	// be the owner's edit rather than damage.
	Mutable bool
	// SignatureCache reports that files can carry a signature cache entry a read may reuse; Media
	// without one are read completely.
	SignatureCache bool
	// Buffered reports a Session that holds a buffer itself, beside the one of the transfer run.
	Buffered bool
}

// Backend is the format layer of one Media kind and, for a Tape, one format. It opens the read and
// write Sessions of its medium from the device layer's handles and the values of an Attempt. A Backend
// never receives a Job database and never reads or writes the Library except through the Attempt's
// lookups.
type Backend interface {
	// Describe returns the profile of a medium that has no record, from what identification reported
	// and the profile the user gave, if any.
	Describe(identified *device.Identification, given *entity.MediaProfile) (*entity.MediaProfile, error)
	// OpenRead opens the Media the Job resolved for this attempt behind the selected physical target.
	// The Job identified the medium first, because it needs the identity to find the record.
	OpenRead(ctx context.Context, a *Attempt, target *entity.ReadMediaTarget, media *Descriptor, identified *device.Identification) (ReadSession, error)
	// OpenWrite opens a write. It does the device work through its own device handle, each step at the
	// point its scripts require: it acquires the device, runs any check that must precede a script,
	// identifies the medium, looks up the Library record of the identity through a.Media and checks
	// FORMAT or APPEND eligibility, all under the lease.
	OpenWrite(ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget) (WriteSession, error)
}

// WithCapacity returns a copy of the Descriptor that reports the capacity of the medium.
func (d *Descriptor) WithCapacity(bytes int64) *Descriptor {
	reported := *d
	reported.CapacityBytes = bytes
	return &reported
}

// Descriptor contains the Library identity and immutable profile for one physical session.
// It is a boundary value, not a Library persistence row.
// Runtime times stay as time.Time; Library converts them to checked persisted nanoseconds.
type Descriptor struct {
	ID            int64
	Kind          entity.MediaKind
	Identity      string
	Name          string
	Profile       *entity.MediaProfile
	CreateTime    time.Time
	CapacityBytes int64
	WrittenBytes  int64
}

// Session describes one prepared physical Media.
type Session interface {
	Capabilities() Capabilities
	Media() *Descriptor
}

// ReadRequest binds the frozen on-Media path and its optional physical storage facts: where the copy
// lies and, when its record holds one, the stored size it occupies there.
type ReadRequest struct {
	Path       string
	Storage    *entity.StoragePosition
	StoredSize *int64
}

// SourceRef selects exactly one native filesystem path or transfer content source.
type SourceRef struct {
	Path    string
	Content transfer.ContentSource
}

// Validate rejects absent or ambiguous source variants.
func (r SourceRef) Validate() error {
	if (r.Path == "") == (r.Content == nil) {
		return fmt.Errorf("Media source must select exactly one path or content endpoint")
	}
	return nil
}

// ContentTarget is a transfer content target of a Media. After a successful Finish it also reports where
// its file landed.
type ContentTarget interface {
	transfer.ContentTarget
	// Position returns the file's positioning snapshot and the bytes it occupies on Media. A tar member's
	// position waits until its last frame is written. Either is nil when the Media reports none.
	Position() (*entity.StoragePosition, *int64)
}

// TargetRef selects exactly one native filesystem path or transfer content target.
type TargetRef struct {
	Path    string
	Content ContentTarget
	// MediaPath is the path the copy takes on the Media, after the naming function resolved any
	// taken name; a compressed copy's path ends in its suffix.
	MediaPath string
	// Encoding, when set, stores the native Path as a compressed copy; Path then ends in its suffix.
	Encoding *Encoding
	// Listed marks a copy the Media takes from its original when it is finalized, as a Disc burn
	// does for a copy stored as is: the engine reads and hashes the original and writes nothing, so the
	// target has neither Path nor Content.
	Listed bool
	// Copied, when set, receives the original's path once the copy's result is accepted, for a
	// Media that finalizes its files together; a copy that failed is never reported.
	Copied func(source string)
}

// Validate rejects absent or ambiguous target variants.
func (r TargetRef) Validate() error {
	if r.Listed {
		if r.Path != "" || r.Content != nil || r.Encoding != nil {
			return fmt.Errorf("Media listed target must have no path, content endpoint or encoding")
		}
		return nil
	}
	if (r.Path == "") == (r.Content == nil) {
		return fmt.Errorf("Media target must select exactly one path or content endpoint")
	}
	return nil
}

// Identifier is the path the engine reports the copy under: the native Path, or display for a content
// endpoint, which the endpoint's caller names. It is empty for a listed copy, which writes nothing.
func (r TargetRef) Identifier(display string) string {
	if r.Content != nil {
		return display
	}
	return r.Path
}

// Position returns, after a target's successful Finish, an independent positioning snapshot and the
// bytes its file occupies on Media, which a tar member's position waits for once. A native target and an
// endpoint without positioning return nil, nil; the engine reports a compressed native target's stored
// size in its result.
func (r TargetRef) Position() (*entity.StoragePosition, *int64) {
	if r.Content == nil {
		return nil, nil
	}
	return r.Content.Position()
}

// Encoder returns the target encoder of a compressed native target; a target stored as is has a
// nil encode.
func (r TargetRef) Encoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	if r.Encoding == nil {
		return "", nil
	}
	return r.Encoding.encoder()
}

// Suffix returns the name suffix of a compressed native target, or "" for one stored as is.
func (r TargetRef) Suffix() string {
	if r.Encoding == nil {
		return ""
	}
	return compression.Suffix(r.Encoding.Stream.Algorithm)
}

// ReadSession exposes one prepared Media as a transfer source. Media reports the capacity of the
// medium. A Media that has nothing to plan or capture returns the natural value: no provider, an
// empty order key, no captured Index.
type ReadSession interface {
	Session
	Source(ReadRequest) (SourceRef, error)
	// OpenObject reads the stored bytes of a Media series member's object at place, from the byte at offset
	// to the object's end, without interpreting them. An object that is not on the Media is fs.ErrNotExist.
	// On a Tape nothing else may be read until it is closed. ReadSeriesHeader, ReadDataArea and
	// OpenParityShard read what the objects hold.
	OpenObject(ctx context.Context, place *entity.SeriesPlace, offset uint64) (io.ReadCloser, error)
	// WalkInventory enumerates the files the Media lists now, in bounded pages. With content the
	// listing of packed files, which passes over their content, also reads and hashes it, and reports to
	// content each number of bytes it read.
	WalkInventory(ctx context.Context, content func(read int), yield func(*InventoryEntry) error) error
	// ReadOrder returns the provider that prices the Media's read order and the reason it has none.
	ReadOrder(context.Context) (ReadOrderProvider, string, error)
	// ReadOrderPlanned reports the effective order and reason after planning or its fallback.
	ReadOrderPlanned(entity.TapeReadOrder, string)
	// OrderKey orders a copy whose record has no extents by where it starts on this Media, as the
	// key entity.StorageOrder gives a recorded copy. An empty file's key is empty. An error
	// wrapping ErrReadUnavailable ends the read; any other is that copy's own failure.
	OrderKey(ReadRequest) ([]byte, error)
	// Finalize ends the Session and returns the Index its filesystem captured when it was
	// unmounted, nil when the Media leaves none.
	Finalize(context.Context, error) (FinalInventory, error)
}

// InventoryEntry describes a freshly enumerated file or an entry the listing could not read, never a
// catalog expectation.
type InventoryEntry struct {
	Path    string
	Info    os.FileInfo
	Storage *entity.StoragePosition
	// StoredSize is the bytes a copy YATM compressed, or any tar copy, occupies on Media; nil for a copy
	// that occupies its size.
	StoredSize *int64
	// Err is a failure the backend reports and then continues past, unless yield stops the listing.
	// An entry with no Info names a directory the backend could not open or list, or a child it could
	// not stat, and carries nothing else. An entry with Info is a file whose own facts the backend
	// could not read, such as its LTFS start.
	Err error
	// Signature is the file's signature entry, which a backend over a mounted filesystem reads
	// once while it lists the file; any other backend leaves it empty.
	Signature SignatureRead
	// SHA256 is the hash of the content of a packed file that the listing was asked to read and verified
	// whole; any other listing leaves it empty.
	SHA256 []byte
}

// SignatureRead is one read of a file's signature entry: the entry, whether it describes the
// file's current version, and the error that stopped the read. A file without an entry reads as
// Missing with no error.
type SignatureRead struct {
	Entry  signature.Entry
	Status signature.Status
	Err    error
}

// CompletedFile is one physically confirmed on-Media file after finalization; Size is its bytes on Media.
type CompletedFile struct {
	Path    string
	Size    int64
	Storage *entity.StoragePosition
}

// FinalInventory walks physically confirmed files in bounded order.
type FinalInventory func(context.Context, func(*CompletedFile) error) error

// WriteResult describes physical facts a Job owner may reconcile with its own manifest.
type WriteResult struct {
	Media     *Descriptor
	Inventory FinalInventory
	// Stop retains admission/write causes first observed during finalization; it is not a physical failure.
	Stop error
	// ReadBack, when set, is the written Media opened for reading the files back before publication;
	// the Job owner keeps only files whose content matches and must Finalize it.
	ReadBack ReadSession
	// DataObject is the data object this write added to a Media series member, with the bytes the Media kept;
	// nil when no file of it can be published, and for a write outside a series. Record it before its files.
	DataObject      *entity.SeriesDataObject
	finalizeStorage func(staged *entity.StoragePosition, stored *int64) (*entity.StoragePosition, error)
}

// FinalizeStorage reconciles staged positioning and the stored size with this result's physical completion.
// A nil output for a non-nil input excludes that incomplete member. Native backends retain
// their input and existing Inventory; absent storage is never a completion flag.
func (r *WriteResult) FinalizeStorage(staged *entity.StoragePosition, stored *int64) (*entity.StoragePosition, error) {
	if r.finalizeStorage == nil {
		return staged, nil
	}
	return r.finalizeStorage(staged, stored)
}

// WriteSession exposes one prepared Media as a transfer target.
type WriteSession interface {
	Session
	// ReservePaths gives the naming function the names of the files of the write ahead of the one
	// it names: planned reports whether a file ahead of relative is itself named path.
	ReservePaths(planned func(path, relative string) (bool, error))
	// Reservations tracks the compressed copies whose targets reserved capacity before their stored
	// size is known; none are open on a Media that reserves nothing.
	Reservations() *Reservations
	Target(relative string, size int64) (TargetRef, error)
	Finalize(context.Context, error) (*WriteResult, error)
}

// DeviceOptions maps a Media access pattern onto transfer scheduling.
func DeviceOptions(access Access) []transfer.DeviceOption {
	switch access {
	case AccessConcurrentRandom:
		return []transfer.DeviceOption{transfer.DeviceThreads(concurrentFiles)}
	case AccessRandom:
		return []transfer.DeviceOption{transfer.DeviceThreads(1)}
	case AccessSequential:
		return []transfer.DeviceOption{transfer.LinearDevice(true)}
	default:
		return nil
	}
}

// WriteOptions returns how the engine writes to a session's Media: in the pattern the Media takes, and
// for a Tape with a weight that puts the reads that feed it before other I/O on their disk, so that the
// Tape keeps its speed.
func WriteOptions(session WriteSession) []transfer.Option {
	options := []transfer.Option{transfer.SetToDevice(DeviceOptions(session.Capabilities().Write)...)}
	if media := session.Media(); media != nil && media.Profile.GetTape() != nil {
		options = append(options, transfer.WithSourceWeight(transfer.TapeFeedWeight))
	}
	return options
}

// CapabilitiesForProfile derives runtime behavior from one typed Media profile.
func CapabilitiesForProfile(profile *entity.MediaProfile) (Capabilities, error) {
	if profile == nil {
		return Capabilities{}, errors.New("Media profile is nil")
	}
	if profile.Series != nil && profile.Kind != nil {
		return seriesCapabilities(), nil
	}
	switch profile.Kind.(type) {
	case *entity.MediaProfile_Tape:
		return Capabilities{Read: AccessSequential, Write: AccessSequential}, nil
	case *entity.MediaProfile_Volume:
		return volumeCapabilities(profile.GetVolume().GetSequentialWrite()), nil
	case *entity.MediaProfile_Disc:
		return Capabilities{Read: AccessRandom, Write: AccessSequential}, nil
	default:
		return Capabilities{}, errors.New("Media profile kind is unspecified")
	}
}

// ToEntity converts runtime capabilities for an API reply.
func (c Capabilities) ToEntity() *entity.Capabilities {
	return &entity.Capabilities{Read: accessToEntity(c.Read), Write: accessToEntity(c.Write), Mutable: c.Mutable, SignatureCache: c.SignatureCache}
}

// accessToEntity converts runtime capabilities for durable storage.
func accessToEntity(value Access) entity.MediaAccess {
	switch value {
	case AccessConcurrentRandom:
		return entity.MediaAccess_MEDIA_ACCESS_CONCURRENT_RANDOM
	case AccessRandom:
		return entity.MediaAccess_MEDIA_ACCESS_RANDOM
	case AccessSequential:
		return entity.MediaAccess_MEDIA_ACCESS_SEQUENTIAL
	default:
		return entity.MediaAccess_MEDIA_ACCESS_UNSPECIFIED
	}
}
