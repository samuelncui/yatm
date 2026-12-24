package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
)

// tarVoidRecord marks a zero-size member that voids the immediately preceding member of the same
// name: the writer padded that member after its source failed, and inventory drops both.
const tarVoidRecord = "YATM.void"

// tarSettled marks a failure that ended only its own member and left the Session usable, so the
// copy engine keeps admitting later members.
func tarSettled(err error) error {
	return fmt.Errorf("%w, %w", transfer.ErrMemberSettled, err)
}

// tarRecordDevice supplies qualified record evidence and serialized Tape navigation.
// Preparation, identity, mode changes and device ownership remain with the constructor owner.
type tarRecordDevice interface {
	Read(context.Context, []byte) (tape.RecordResult, error)
	Write(context.Context, []byte) (tape.RecordResult, error)
	Rewind(context.Context) error
	Space(context.Context, byte, int32) error
	Filemarks(context.Context, uint32) error
}

// tarNavigator supplies reload-stable host-next logical addresses, with one object
// per complete record or filemark. Preparation must qualify that convention before
// providing this optional interface; command support alone is insufficient. Its address width
// selects LOCATE(16) for 64 bits or LOCATE(10) for 32 bits.
type tarNavigator interface {
	Position(context.Context) (tape.Position, error)
	Locate(context.Context, uint32, uint64) error
	AddressBits() uint32
}

// TarSessionOptions contains facts established by preparation, never inferred from tar bytes.
type TarSessionOptions struct {
	Media     *Descriptor
	Mode      tape.RecordMode
	Navigator tarNavigator
	Capacity  *TarCapacityOptions
	// Compression writes a compressed Tape file: the tar stream inside a stream of independent frames,
	// every member starting a new frame, with content the rule does not compress in Raw frames. nil
	// writes plain tar. Reads detect either form.
	Compression *Compression
	TapeFile    uint64
	// Existing, for a write Session, reports what the Media already holds at a member path, so that a
	// taken name takes the next number; nil means the Media holds nothing.
	Existing func(path string) (PathEntry, error)
	// Offset is the byte offset of TapeFile's first byte from the beginning of partition zero; a
	// read Session starts with the device positioned there.
	Offset uint64
	// Release restores the device and closes its descriptors once the Session ends, successfully or not,
	// and unloads the cartridge.
	Release func(context.Context) error
	// Logger receives the closing filemark outcome of a write Session; nil logs to a new logger.
	Logger    *logrus.Logger
	ReadModel *ReadCostModel
	// ReadOrderReason is why the Session offers no read order, decided once at preparation; empty offers
	// the provider while the model stays valid.
	ReadOrderReason    string
	ReadTiming         *entity.TapeReadTiming
	ReadCompletion     *ReadCompletion
	ReadPlanningBudget time.Duration
	// ReadOrderPlanned receives the effective order and reason once planning or its fallback settles.
	ReadOrderPlanned func(entity.TapeReadOrder, string)
}

// checkTarOptions validates the prepared options and returns the Media and capabilities of the Session.
func checkTarOptions(device tarRecordDevice, options TarSessionOptions) (sessionInfo, error) {
	// Refuse an unbounded or incompatible record allocation before any device operation.
	if device == nil || options.Media == nil || options.Release == nil {
		return sessionInfo{}, errors.New("tar session requires a device, Media and release")
	}
	mode := options.Mode
	if mode.MaximumBytes <= 0 || mode.MaximumBytes > tape.MaxTransferBytes || mode.MaximumBytes%512 != 0 {
		return sessionInfo{}, errors.New("tar record maximum must be supported and 512-byte aligned")
	}
	if mode.FixedBytes != 0 && mode.FixedBytes != mode.MaximumBytes {
		return sessionInfo{}, errors.New("tar fixed record size must equal its maximum")
	}
	if options.Navigator != nil && options.Navigator.AddressBits() != 32 && options.Navigator.AddressBits() != 64 {
		return sessionInfo{}, errors.New("tar navigator must supply a 32-bit or 64-bit logical address")
	}
	capabilities, err := CapabilitiesForProfile(options.Media.Profile)
	return sessionInfo{Descriptor: options.Media, Caps: capabilities}, err
}

// tarStream names a Tape file in read planning; it is never part of a member name.
func tarStream(file uint64) string { return fmt.Sprintf("tapefile/%016x", file) }

func checkTarPath(name string) error {
	if !utf8.ValidString(name) {
		return errors.New("tar member path is not UTF-8")
	}
	if err := entity.ValidateRelativePath(name); err != nil {
		return err
	}
	return nil
}

func tarStorage(file, offset, end uint64) *entity.StoragePosition {
	metadata := &entity.TarMetadata{TapeFile: file, OffsetBytes: offset, EndOffsetBytes: end}
	return &entity.StoragePosition{Order: entity.TarStorageOrder(metadata), Metadata: &entity.StorageMetadata{
		Backend: &entity.StorageMetadata_Tar{Tar: metadata},
	}}
}

func tarLocator(request ReadRequest) (*entity.TarMetadata, error) {
	// Read only frozen locators; a physical path cannot supply missing placement evidence.
	if request.Storage == nil || request.Storage.Metadata == nil || request.Storage.Metadata.GetTar() == nil {
		return nil, errors.New("tar source requires member storage metadata")
	}
	locator := request.Storage.Metadata.GetTar()
	if err := entity.ValidateTarMetadata(locator); err != nil {
		return nil, err
	}
	if !bytes.Equal(request.Storage.Order, entity.TarStorageOrder(locator)) {
		return nil, errors.New("tar storage order does not match its locator")
	}
	if err := checkTarPath(request.Path); err != nil {
		return nil, err
	}
	return locator, nil
}
