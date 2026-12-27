package media

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// Attempt carries the values the flow froze at admission for one Media operation. The Backend takes
// everything it needs from it and from the leased device handles; it never reaches the Library or
// the Settings itself.
type Attempt struct {
	JobID  int64
	Leases *device.Leases
	Logger *logrus.Logger
	// Wait reports a shared-device wait so the Job can publish its waiting phase; nil reports nothing.
	Wait func(waiting bool)
	// Work is the directory staging and mount points are made under.
	Work string
	// Compression is the write's frozen Compression choice.
	Compression *Compression
	// Buffer is how many bytes a Session that packs files into a Tape, or reads them from one, holds itself.
	Buffer int64
	// Series makes the write one of a Media series member; nil writes a Media outside a series.
	Series *SeriesWrite
	// Continue returns the Series of an APPEND whose Media turns out to be a Media series member, once the
	// Backend resolved its record; its error refuses the write before the Media changes. Nil refuses every
	// APPEND to a member.
	Continue func(ctx context.Context, media *Descriptor) (*SeriesWrite, error)
	// Media looks up the Library record of the Backend's kind by identity; it returns nil for none.
	Media func(ctx context.Context, identity string) (*Descriptor, error)
	// Recorded returns the lookup of the paths that the Library record of a Media holds.
	Recorded func(ctx context.Context, mediaID int64) func(path string) (PathEntry, error)
	// TapeDir makes and returns the directory the Tape scripts of one Tape receive as WORK_DIR.
	TapeDir func(ctx context.Context, barcode string) (string, error)
	// TapeSettings reads the Device settings of a Tape drive as the attempt froze them at admission.
	TapeSettings func(ctx context.Context, device string) (*TapeSettings, error)
	// PreparedRead publishes the record of a prepared Tape read Session, and PreparedReadPlanned
	// settles it with the effective order once planning has finished.
	PreparedRead        func(device string, value *entity.TapePreparedRead)
	PreparedReadPlanned func(device string, preparedAt int64, order entity.TapeReadOrder, reason string)
	// TapeWritten receives what the drive reported at the end of a Tape write, whatever its outcome, just
	// before the unload; nil leaves the drive unasked.
	TapeWritten func(*TapeWriteReport)
}

// AcquireDevice waits for one shared Media resource and restores the caller's phase afterwards.
func (a *Attempt) AcquireDevice(ctx context.Context, acquire func(context.Context, func()) error) error {
	if a.Wait == nil {
		return acquire(ctx, nil)
	}
	err := acquire(ctx, func() { a.Wait(true) })
	a.Wait(false)
	return err
}

// RecordedPaths looks a path up among the Library's Positions of the Media, which the Media's own
// inventory is not read for; a Media without a record, as every Media a FORMAT creates, holds nothing,
// so it is nil.
func (a *Attempt) RecordedPaths(ctx context.Context, media *Descriptor) func(string) (PathEntry, error) {
	if media == nil || media.ID == 0 || a.Recorded == nil {
		return nil
	}
	return a.Recorded(context.WithoutCancel(ctx), media.ID)
}

// Backends picks the Backend of a Media kind and Tape format. It is the only place that switches on
// them when a Session opens or a medium without a record is described.
type Backends struct {
	Disks *device.HardDisks
	Discs *device.Discs
	Tapes *device.Tapes
}

// For returns the Backend of kind and, for a Tape, of the profile's format.
func (b *Backends) For(kind entity.MediaKind, profile *entity.MediaProfile) (Backend, error) {
	switch kind {
	case entity.MediaKind_MEDIA_KIND_TAPE:
		return b.tape(profile.GetTape().FormatName())
	case entity.MediaKind_MEDIA_KIND_VOLUME:
		return newVolumeBackend(b.Disks), nil
	case entity.MediaKind_MEDIA_KIND_DISC:
		return &discBackend{discs: b.Discs}, nil
	}
	return nil, fmt.Errorf("Media kind is unsupported, kind=%s", kind)
}

// ForWrite returns the Backend of an Archive target. A Tape FORMAT takes the format the request names;
// a Tape APPEND takes the format of the registered Media of its barcode, which the Backend reads
// again under the lease.
func (b *Backends) ForWrite(ctx context.Context, a *Attempt, target *entity.ArchiveMediaTarget) (Backend, error) {
	if target.GetKind() != entity.MediaKind_MEDIA_KIND_TAPE {
		return b.For(target.GetKind(), nil)
	}
	format := target.GetProfile().GetTape().FormatName()
	if target.GetMode() == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND {
		barcode, err := entity.NormalizeTapeBarcode(target.GetIdentity())
		if err != nil {
			return nil, err
		}
		stored, err := a.Media(ctx, barcode)
		if err != nil {
			return nil, err
		}
		if stored == nil || stored.Profile.GetTape() == nil {
			return nil, usertext.With(fmt.Errorf("APPEND requires available registered Tape Media"), "This Tape is not in the Library. Select FORMAT, or first run a Media Scan of the Tape.")
		}
		format = stored.Profile.GetTape().FormatName()
	}
	return b.tape(format)
}

func (b *Backends) tape(format string) (Backend, error) {
	switch format {
	case entity.TapeFormatLTFSV1:
		return &ltfsBackend{tapes: b.Tapes}, nil
	case entity.TapeFormatTarPAXV1:
		return &tarBackend{tapes: b.Tapes}, nil
	case "":
		return nil, usertext.With(errors.New("Tape format is missing; give its format, and for tar its record mode, record size and key"), "Select the Tape format. For tar, also give the record mode, record size and key.")
	}
	return nil, fmt.Errorf("Tape format is unsupported")
}
