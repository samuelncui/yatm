package entity

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode"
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

// NormalizeTapeBarcode returns the six-character upper-case form of a user-supplied Tape barcode.
func NormalizeTapeBarcode(value string) (string, error) {
	barcode := strings.ToUpper(strings.TrimSpace(value))
	if len(barcode) != 6 {
		return "", fmt.Errorf("Tape barcode must contain 6 characters")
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
