package entity

import (
	"bytes"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTarMemberNeedsAStoredSize(t *testing.T) {
	for _, tc := range []struct {
		name   string
		start  uint64
		stored *int64
		valid  bool
	}{
		{"first Tape file", 0, proto.Int64(500), true},
		{"frames need no alignment", 1000, proto.Int64(499), true},
		{"no stored size", 1024, nil, false},
		{"zero stored size", 1000, proto.Int64(0), false},
		{"negative stored size", 1000, proto.Int64(-1), false},
		{"last representable byte", math.MaxUint64 - 500, proto.Int64(500), true},
		{"beyond the offset range", math.MaxUint64 - 500, proto.Int64(501), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.valid, ValidateTarMember(&TarMetadata{TapeFile: 1, OffsetBytes: tc.start}, tc.stored) == nil)
		})
	}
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

func TestTarRecordSizeLimit(t *testing.T) {
	// The built-in policy is variable 512 KiB records; every check of a policy accepts at most 4 MiB.
	require.True(t, proto.Equal(NewTarFormat(TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 512<<10), MergeTarFormat()))
	for _, mode := range []TapeRecordMode{TapeRecordMode_TAPE_RECORD_MODE_FIXED, TapeRecordMode_TAPE_RECORD_MODE_VARIABLE} {
		require.NoError(t, ValidateTarProfile(NewTarFormat(mode, 4<<20)))
		require.ErrorContains(t, ValidateTarProfile(NewTarFormat(mode, 4<<20+512)), "4194304")
	}
	require.NoError(t, ValidateTarFormat(&TarFormat{RecordBytes: proto.Uint32(4 << 20)}))
	require.Error(t, ValidateTarFormat(&TarFormat{RecordBytes: proto.Uint32(8 << 20)}))
}

func TestTarMemberOfADataObject(t *testing.T) {
	// A data object's path names its write in one spelling.
	for path, want := range map[string]uint64{
		".yatm/data/1.tar.zst": 1, ".yatm/data/12.tar.lz4": 12, ".yatm/data/0.tar.zst": 0, ".yatm/data/01.tar.zst": 0,
		".yatm/data/1.tar": 0, ".yatm/data/1.tar.zst.tmp": 0, ".yatm/data/a/1.tar.zst": 0, ".yatm/parity/1-1.tar.zst": 0, "data/1.tar.zst": 0,
	} {
		number, known := DataObjectNumber(path)
		require.Equal(t, want != 0, known, path)
		if known {
			require.Equal(t, want, number)
		}
		require.Equal(t, known, ValidateTarMember(&TarMetadata{ObjectPath: path, OffsetBytes: 7}, proto.Int64(1)) == nil, path)
	}
	require.Error(t, ValidateTarMember(&TarMetadata{ObjectPath: ".yatm/data/1.tar.zst", TapeFile: 1}, proto.Int64(1)))

	// Copies read in write order, then by offset; a string order would put write 10 before write 9.
	order := func(path string, offset uint64) []byte {
		return TarStorageOrder(&TarMetadata{ObjectPath: path, OffsetBytes: offset})
	}
	first, second, third := order(".yatm/data/9.tar.zst", 5), order(".yatm/data/9.tar.zst", 600), order(".yatm/data/10.tar.lz4", 0)
	require.Negative(t, bytes.Compare(first, second))
	require.Negative(t, bytes.Compare(second, third))
}
