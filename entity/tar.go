package entity

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
)

// TarStorageOrder encodes the physical Tape file and the member's first byte offset.
func TarStorageOrder(value *TarMetadata) []byte {
	order := make([]byte, 16)
	binary.BigEndian.PutUint64(order, value.GetTapeFile())
	binary.BigEndian.PutUint64(order[8:], value.GetOffsetBytes())
	return order
}

// ValidateTarMetadata checks what a tar member locator holds however the member is stored: an end
// after the first byte. ValidateTarMember adds the check its stored size decides.
func ValidateTarMetadata(value *TarMetadata) error {
	if value == nil {
		return fmt.Errorf("tar member locator is missing")
	}
	if value.EndOffsetBytes <= value.OffsetBytes {
		return fmt.Errorf("tar member locator has invalid byte offsets")
	}
	return nil
}

// ValidateTarMember checks a durable tar member locator with the member's stored size. A plain member
// has no stored size and spans whole 512-byte tar blocks; a compressed member's frames, which need not
// align, occupy exactly its stored size.
func ValidateTarMember(value *TarMetadata, storedSize *int64) error {
	if err := ValidateTarMetadata(value); err != nil {
		return err
	}
	if storedSize == nil {
		if value.OffsetBytes%512 != 0 || value.EndOffsetBytes%512 != 0 {
			return fmt.Errorf("plain tar member locator is not 512-byte aligned")
		}
		return nil
	}
	if *storedSize <= 0 || uint64(*storedSize) != value.EndOffsetBytes-value.OffsetBytes {
		return fmt.Errorf("compressed tar member stored size differs from its locator extent")
	}
	return nil
}

// Tar locator offsets count bytes on Tape from the beginning of partition zero (BOT), and Tape files
// number from 0. Every Tape file ends with a full record, so the logical object holding byte
// offset of Tape file n is n (the filemarks before it) plus offset / recordBytes (the full records
// before it). TarObject and TarOffset are the only conversions between the two.

// TarObject returns the logical object holding byte offset of tapeFile and the byte's position
// inside that record; known is false when the object is not representable.
func TarObject(tapeFile, offset uint64, recordBytes uint32) (object uint64, within uint32, known bool) {
	if recordBytes == 0 {
		return 0, 0, false
	}
	records := offset / uint64(recordBytes)
	if tapeFile > math.MaxUint64-records {
		return 0, 0, false
	}
	return tapeFile + records, uint32(offset % uint64(recordBytes)), true
}

// TarOffset returns the byte offset of the first byte of logical object, a record of tapeFile or
// the position just after its last filemark; known is false when no such offset exists.
func TarOffset(object, tapeFile uint64, recordBytes uint32) (offset uint64, known bool) {
	if recordBytes == 0 || object < tapeFile {
		return 0, false
	}
	high, offset := bits.Mul64(object-tapeFile, uint64(recordBytes))
	return offset, high == 0
}

// NewTarFormat returns a tar format with both record fields set, as a stored profile holds it.
func NewTarFormat(mode TapeRecordMode, bytes uint32) *TarFormat {
	return &TarFormat{RecordMode: &mode, RecordBytes: &bytes}
}

// ValidateTarProfile validates the record policy a tar Tape is read and appended with: both fields set.
func ValidateTarProfile(tar *TarFormat) error {
	if tar == nil {
		return fmt.Errorf("tar Media profile is missing")
	}
	if tar.RecordMode == nil || tar.RecordBytes == nil {
		return fmt.Errorf("tar Media profile must set the record mode and record bytes")
	}
	return ValidateTarRecordPolicy(tar.GetRecordMode(), tar.GetRecordBytes())
}

// ValidateTarRecordPolicy checks supported units; device compatibility is an attempt concern.
func ValidateTarRecordPolicy(mode TapeRecordMode, size uint32) error {
	if mode != TapeRecordMode_TAPE_RECORD_MODE_FIXED && mode != TapeRecordMode_TAPE_RECORD_MODE_VARIABLE {
		return fmt.Errorf("tar record mode must be FIXED or VARIABLE")
	}
	if size == 0 || size%512 != 0 {
		return fmt.Errorf("tar record bytes must be a positive multiple of 512")
	}
	return nil
}

// ValidateTarFormat checks optional write defaults without substituting runtime values.
func ValidateTarFormat(value *TarFormat) error {
	if value == nil {
		return nil
	}

	// An unset field is replaced by a supported unit so only supplied fields can fail.
	mode, size := TapeRecordMode_TAPE_RECORD_MODE_FIXED, uint32(512)
	if value.RecordMode != nil {
		mode = value.GetRecordMode()
	}
	if value.RecordBytes != nil {
		size = value.GetRecordBytes()
	}
	return ValidateTarRecordPolicy(mode, size)
}

// CompareTapeBytePosition orders positions within one partition by logical object, then offset.
func CompareTapeBytePosition(a, b *TapeBytePosition) int {
	if a.LogicalObject != b.LogicalObject {
		return cmp.Compare(a.LogicalObject, b.LogicalObject)
	}
	return cmp.Compare(a.OffsetBytes, b.OffsetBytes)
}
