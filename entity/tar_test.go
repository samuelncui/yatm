package entity

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTarMetadataOffsets(t *testing.T) {
	for _, tc := range []struct {
		name             string
		file, start, end uint64
		stored           *int64
		locator, member  bool
	}{
		{"plain block", 1, 1024, 1536, nil, true, true},
		{"first Tape file", 0, 0, 1024, nil, true, true},
		{"empty range", 1, 1024, 1024, nil, false, false},
		{"reversed", 1, 1536, 1024, nil, false, false},
		{"plain unaligned start", 1, 1000, 1536, nil, true, false},
		{"plain unaligned end", 1, 1024, 1500, nil, true, false},
		{"compressed extent", 1, 1000, 1500, proto.Int64(500), true, true},
		{"compressed aligned extent", 1, 1024, 1536, proto.Int64(512), true, true},
		{"compressed size differs", 1, 1000, 1500, proto.Int64(499), true, false},
		{"compressed zero size", 1, 1000, 1500, proto.Int64(0), true, false},
		{"compressed first Tape file", 0, 0, 500, proto.Int64(500), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The locator check holds for every member; only the stored size decides alignment.
			value := &TarMetadata{TapeFile: tc.file, OffsetBytes: tc.start, EndOffsetBytes: tc.end}
			require.Equal(t, tc.locator, ValidateTarMetadata(value) == nil)
			require.Equal(t, tc.member, ValidateTarMember(value, tc.stored) == nil)
		})
	}
	require.Error(t, ValidateTarMetadata(nil))
	require.Error(t, ValidateTarMember(nil, proto.Int64(1)))
}

func TestTarObjectCountsFilemarksAndFullRecords(t *testing.T) {
	// Tape file 2 of a 4096-byte profile after a one-record Tape file 0 and a three-record Tape file 1.
	object, within, known := TarObject(2, 4*4096+1536, 4096)
	require.True(t, known)
	require.Equal(t, uint64(6), object)
	require.Equal(t, uint32(1536), within)
	offset, known := TarOffset(object, 2, 4096)
	require.True(t, known)
	require.Equal(t, uint64(4*4096), offset)

	// Tape file 0 starts at BOT, object 0; Tape file 1 follows its single filemark.
	object, within, known = TarObject(0, 0, 4096)
	require.True(t, known)
	require.Zero(t, object)
	require.Zero(t, within)
	object, _, _ = TarObject(1, 4096, 4096)
	require.Equal(t, uint64(2), object)
	offset, known = TarOffset(0, 0, 4096)
	require.True(t, known)
	require.Zero(t, offset)
	offset, known = TarOffset(2, 1, 4096)
	require.True(t, known)
	require.Equal(t, uint64(4096), offset)

	// Unrepresentable conversions are unknown rather than wrapped.
	_, _, known = TarObject(math.MaxUint64, 4096, 4096)
	require.False(t, known)
	_, _, known = TarObject(1, 0, 0)
	require.False(t, known)
	_, known = TarOffset(1, 2, 4096)
	require.False(t, known)
	_, known = TarOffset(math.MaxUint64, 0, 4096)
	require.False(t, known)
}

func TestTarProfileValidatesTheRecordPolicy(t *testing.T) {
	profile := NewTarFormat(TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144)
	require.NoError(t, ValidateTarProfile(profile))
	require.Error(t, ValidateTarProfile(nil))
	require.Error(t, ValidateTarProfile(&TarFormat{RecordBytes: proto.Uint32(262144)}))
	require.Error(t, ValidateTarProfile(&TarFormat{RecordMode: TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum()}))
	require.Error(t, ValidateTarProfile(NewTarFormat(TapeRecordMode_TAPE_RECORD_MODE_FIXED, 100)))
	require.Error(t, ValidateTarProfile(NewTarFormat(TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED, 512)))
}
