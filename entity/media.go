package entity

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Tape format names that Tape device settings and write requests accept; a profile holds the
// format as the TapeProfile oneof.
const (
	TapeFormatLTFSV1   = "ltfs_v1"
	TapeFormatTarPAXV1 = "tar_pax_v1"
)

// Volume types an identification reports; HM-SMR takes sequential writes only.
const (
	VolumeTypeHDD   = "HDD"
	VolumeTypeHMSMR = "HM-SMR"
)

var (
	_ = sql.Scanner(&MediaProfile{})
	_ = driver.Valuer(&MediaProfile{})
)

func (x *MediaProfile) Scan(src any) error {
	return Scan(x, src)
}

func (x *MediaProfile) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}

// MediaKind names the Media kind a profile belongs to; an unset profile has none.
func (x *MediaProfile) MediaKind() MediaKind {
	switch x.GetKind().(type) {
	case *MediaProfile_Tape:
		return MediaKind_MEDIA_KIND_TAPE
	case *MediaProfile_Volume:
		return MediaKind_MEDIA_KIND_VOLUME
	case *MediaProfile_Disc:
		return MediaKind_MEDIA_KIND_DISC
	default:
		return MediaKind_MEDIA_KIND_UNSPECIFIED
	}
}

// SameMedia reports whether both profiles describe the same Media: a write changes a member's series
// facts and adds a Tape's write record, everything else stays as FORMAT made it.
func (x *MediaProfile) SameMedia(other *MediaProfile) bool {
	if x == nil || other == nil {
		return x == other
	}
	left, right := proto.Clone(x).(*MediaProfile), proto.Clone(other).(*MediaProfile)
	left.Series, right.Series = nil, nil
	left.TapeWrites, right.TapeWrites = nil, nil
	return proto.Equal(left, right)
}

// DataAreaBytes returns the length of the member's data area: the sum of its data objects.
func (x *SeriesMemberProfile) DataAreaBytes() int64 {
	var total int64
	for _, object := range x.GetDataObjects() {
		total += object.GetLengthBytes()
	}
	return total
}

// DataAreaPiece is the part of a data-area range that one data object holds.
type DataAreaPiece struct {
	Place *SeriesPlace
	// Offset is where the part starts within the object; on a Tape it lies at Place.OffsetBytes + Offset.
	Offset, Length int64
}

// DataAreaRange maps length bytes of the member's data area at offset to the data objects that hold
// them, in order. The range must lie within the recorded data area: what is beyond counts as zeros and
// has no place.
func (x *SeriesMemberProfile) DataAreaRange(offset, length int64) ([]DataAreaPiece, error) {
	if total := x.DataAreaBytes(); offset < 0 || length < 0 || offset > total-length {
		return nil, fmt.Errorf("data area holds %d bytes, not %d at offset %d", total, length, offset)
	}
	var pieces []DataAreaPiece
	for _, object := range x.GetDataObjects() {
		if length == 0 {
			break
		}
		if offset >= object.LengthBytes {
			offset -= object.LengthBytes
			continue
		}
		n := min(length, object.LengthBytes-offset)
		pieces = append(pieces, DataAreaPiece{Place: object.Place, Offset: offset, Length: n})
		offset, length = 0, length-n
	}
	return pieces, nil
}

// DataAreaOffset returns where in the member's data area the copy at locator starts; known is false when
// none of the member's data objects holds it.
func (x *SeriesMemberProfile) DataAreaOffset(locator *TarMetadata) (offset int64, known bool) {
	for _, object := range x.GetDataObjects() {
		// A Tape locator counts from the beginning of the partition, a path locator from the object.
		var inside uint64
		switch place := object.GetPlace().GetPlace().(type) {
		case *SeriesPlace_TapeFile:
			known = locator.GetObjectPath() == "" && place.TapeFile == locator.GetTapeFile() && locator.GetOffsetBytes() >= object.Place.OffsetBytes
			inside = locator.GetOffsetBytes() - object.Place.OffsetBytes
		case *SeriesPlace_Path:
			known, inside = locator.GetObjectPath() == place.Path, locator.GetOffsetBytes()
		}
		if known {
			return offset + int64(inside), inside < uint64(object.LengthBytes)
		}
		offset += object.LengthBytes
	}
	return 0, false
}

// NewTapeProfile returns a Tape profile: tar when tar is set, LTFS otherwise.
func NewTapeProfile(tar *TarFormat, encryptionKey string) *MediaProfile {
	tape := &TapeProfile{EncryptionKey: encryptionKey}
	if tar != nil {
		tape.Format = &TapeProfile_Tar{Tar: tar}
	} else {
		tape.Format = &TapeProfile_Ltfs{Ltfs: &LtfsFormat{}}
	}
	return &MediaProfile{Kind: &MediaProfile_Tape{Tape: tape}}
}

// NewVolumeProfile returns a Volume profile; its type is HM-SMR when the filesystem takes sequential
// writes only.
func NewVolumeProfile(serialNumber string, sequentialWrite bool) *MediaProfile {
	volumeType := VolumeTypeHDD
	if sequentialWrite {
		volumeType = VolumeTypeHMSMR
	}
	return &MediaProfile{
		Type: volumeType, SerialNumber: serialNumber,
		Kind: &MediaProfile_Volume{Volume: &VolumeProfile{SequentialWrite: sequentialWrite}},
	}
}

// NewDiscProfile returns a Disc profile with its filesystem label.
func NewDiscProfile(label string) *MediaProfile {
	return &MediaProfile{Label: label, Kind: &MediaProfile_Disc{Disc: &DiscProfile{}}}
}

// FormatName returns the user-facing format name of the Tape, empty when the profile sets none.
func (x *TapeProfile) FormatName() string {
	switch x.GetFormat().(type) {
	case *TapeProfile_Ltfs:
		return TapeFormatLTFSV1
	case *TapeProfile_Tar:
		return TapeFormatTarPAXV1
	default:
		return ""
	}
}

// TapeBarcodeLength is the number of letters and digits of a Tape barcode.
const TapeBarcodeLength = 6

// NormalizeTapeBarcode returns the six-character upper-case form of a user-supplied Tape barcode.
func NormalizeTapeBarcode(value string) (string, error) {
	barcode := strings.ToUpper(strings.TrimSpace(value))
	if len(barcode) != TapeBarcodeLength {
		return "", fmt.Errorf("Tape barcode must contain %d characters", TapeBarcodeLength)
	}
	for _, character := range barcode {
		if (character < 'A' || character > 'Z') && (character < '0' || character > '9') {
			return "", fmt.Errorf("Tape barcode contains an invalid character, barcode=%q", barcode)
		}
	}
	return barcode, nil
}

// NormalizeMediaIdentity returns the stored form of a Media identity.
func NormalizeMediaIdentity(kind MediaKind, value string) string {
	value = strings.TrimSpace(value)
	if kind == MediaKind_MEDIA_KIND_TAPE {
		return strings.ToUpper(value)
	}
	return value
}

// MaxVolumeIdentityBytes bounds a Volume's identity, the filesystem UUID or label-like ID the disk reports.
const MaxVolumeIdentityBytes = 128

// ValidateVolumeIdentity requires a Volume's identity to be a non-empty single path component of at most
// MaxVolumeIdentityBytes bytes without control characters, since it names the Volume's mount directory.
func ValidateVolumeIdentity(value string) error {
	if err := ValidatePathComponent(value); err != nil {
		return err
	}
	if len(value) > MaxVolumeIdentityBytes {
		return fmt.Errorf("Volume identity exceeds %d bytes, identity=%q", MaxVolumeIdentityBytes, value)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return fmt.Errorf("Volume identity contains a control character, identity=%q", value)
		}
	}
	return nil
}

var (
	_ = sql.Scanner(&SeriesParams{})
	_ = driver.Valuer(&SeriesParams{})
	_ = sql.Scanner(&SeriesPlace{})
	_ = driver.Valuer(&SeriesPlace{})
	_ = sql.Scanner(&ParityGroupData{})
	_ = driver.Valuer(&ParityGroupData{})
)

func (x *SeriesParams) Scan(src any) error { return Scan(x, src) }
func (x *SeriesParams) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}
func (x *SeriesParams) MarshalJSON() ([]byte, error)    { return protoNames.Marshal(x) }
func (x *SeriesParams) UnmarshalJSON(data []byte) error { return protojson.Unmarshal(data, x) }

func (x *SeriesPlace) Scan(src any) error { return Scan(x, src) }
func (x *SeriesPlace) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}
func (x *SeriesPlace) MarshalJSON() ([]byte, error)    { return protoNames.Marshal(x) }
func (x *SeriesPlace) UnmarshalJSON(data []byte) error { return protojson.Unmarshal(data, x) }

func (x *ParityGroupData) Scan(src any) error { return Scan(x, src) }
func (x *ParityGroupData) Value() (driver.Value, error) {
	if x == nil {
		return nil, nil
	}
	return Value(x)
}
func (x *ParityGroupData) MarshalJSON() ([]byte, error)    { return protoNames.Marshal(x) }
func (x *ParityGroupData) UnmarshalJSON(data []byte) error { return protojson.Unmarshal(data, x) }
