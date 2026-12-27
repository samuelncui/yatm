package entity

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestValidateVolumeIdentity(t *testing.T) {
	// Any filesystem ID a disk reports is one path component, not only a UUID.
	for _, identity := range []string{"9ef04c80-e054-41fc-8d7f-ed195eab9b47", "1A2B-3C4D", "5E3B0C0F8A1D2E4F", strings.Repeat("a", 128)} {
		require.NoError(t, ValidateVolumeIdentity(identity), identity)
	}
	for _, identity := range []string{"", ".", "..", "a/b", "a\x00b", "tab\there", "new\nline", "\x7f", strings.Repeat("a", 129), "bad\xff"} {
		require.Error(t, ValidateVolumeIdentity(identity), "%q", identity)
	}
}

func TestDataAreaRange(t *testing.T) {
	// Three data objects of 10, 5 and 20 bytes with an empty one between them.
	object := func(file uint64, offset uint64, length int64) *SeriesDataObject {
		return &SeriesDataObject{Place: &SeriesPlace{Place: &SeriesPlace_TapeFile{TapeFile: file}, OffsetBytes: offset}, LengthBytes: length}
	}
	objects := []*SeriesDataObject{object(2, 100, 10), object(3, 110, 0), object(5, 400, 5), object(6, 405, 20)}
	member := &SeriesMemberProfile{DataObjects: objects}
	require.Equal(t, int64(35), member.DataAreaBytes())
	first, second, third := objects[0].Place, objects[2].Place, objects[3].Place
	for _, test := range []struct {
		offset, length int64
		want           []DataAreaPiece
	}{
		{0, 0, nil},
		{0, 10, []DataAreaPiece{{first, 0, 10}}},
		{3, 4, []DataAreaPiece{{first, 3, 4}}},
		{9, 1, []DataAreaPiece{{first, 9, 1}}},
		{10, 1, []DataAreaPiece{{second, 0, 1}}},
		{9, 2, []DataAreaPiece{{first, 9, 1}, {second, 0, 1}}},
		{10, 5, []DataAreaPiece{{second, 0, 5}}},
		{14, 2, []DataAreaPiece{{second, 4, 1}, {third, 0, 1}}},
		{7, 28, []DataAreaPiece{{first, 7, 3}, {second, 0, 5}, {third, 0, 20}}},
		{0, 35, []DataAreaPiece{{first, 0, 10}, {second, 0, 5}, {third, 0, 20}}},
		{35, 0, nil},
	} {
		pieces, err := member.DataAreaRange(test.offset, test.length)
		require.NoError(t, err)
		require.Equal(t, test.want, pieces, "offset=%d length=%d", test.offset, test.length)
	}

	// A range outside the recorded data area has no place.
	for _, outside := range [][2]int64{{0, 36}, {35, 1}, {36, 0}, {-1, 1}, {0, -1}, {1, 1<<63 - 1}} {
		_, err := member.DataAreaRange(outside[0], outside[1])
		require.Error(t, err, outside)
	}
	_, err := (*SeriesMemberProfile)(nil).DataAreaRange(0, 1)
	require.Error(t, err)
}

func TestMediaProfileSameMedia(t *testing.T) {
	left, right := NewVolumeProfile("serial", false), NewVolumeProfile("serial", false)
	left.Series = &SeriesMemberProfile{WriteState: SeriesWriteState_SERIES_WRITE_STATE_WRITING}
	require.True(t, left.SameMedia(right))
	require.True(t, right.SameMedia(left))
	require.NotNil(t, left.Series, "comparing changes neither profile")
	right.Series = &SeriesMemberProfile{Lost: true}
	require.True(t, left.SameMedia(right))
	require.False(t, left.SameMedia(NewVolumeProfile("other", false)))
	require.False(t, left.SameMedia(nil))
	require.True(t, (*MediaProfile)(nil).SameMedia(nil))
	require.False(t, proto.Equal(left, right))

	// Every write to a Tape adds a record.
	written := NewTapeProfile(nil, "key")
	written.TapeWrites = []*TapeWrite{{WrittenAtNs: 1, DataBytes: proto.Uint64(5)}}
	require.True(t, written.SameMedia(NewTapeProfile(nil, "key")))
	require.False(t, written.SameMedia(NewTapeProfile(nil, "other")))
	require.Len(t, written.TapeWrites, 1)
}

func TestDataAreaOffset(t *testing.T) {
	// A Tape locator counts from the beginning of the partition, a path locator from its object.
	tape := func(file uint64, offset uint64, length int64) *SeriesDataObject {
		return &SeriesDataObject{Place: &SeriesPlace{Place: &SeriesPlace_TapeFile{TapeFile: file}, OffsetBytes: offset}, LengthBytes: length}
	}
	path := func(name string, length int64) *SeriesDataObject {
		return &SeriesDataObject{Place: &SeriesPlace{Place: &SeriesPlace_Path{Path: name}}, LengthBytes: length}
	}
	onTape := &SeriesMemberProfile{DataObjects: []*SeriesDataObject{tape(2, 100, 10), tape(5, 400, 5)}}
	onVolume := &SeriesMemberProfile{DataObjects: []*SeriesDataObject{path(".yatm/data/1.tar.zst", 10), path(".yatm/data/3.tar.zst", 5)}}
	for _, test := range []struct {
		member *SeriesMemberProfile
		copy   *TarMetadata
		want   int64
		known  bool
	}{
		{onTape, &TarMetadata{TapeFile: 2, OffsetBytes: 103}, 3, true},
		{onTape, &TarMetadata{TapeFile: 5, OffsetBytes: 400}, 10, true},
		{onTape, &TarMetadata{TapeFile: 5, OffsetBytes: 405}, 0, false},
		{onTape, &TarMetadata{TapeFile: 5, OffsetBytes: 399}, 0, false},
		{onTape, &TarMetadata{TapeFile: 3, OffsetBytes: 200}, 0, false},
		{onTape, &TarMetadata{ObjectPath: ".yatm/data/1.tar.zst"}, 0, false},
		{onVolume, &TarMetadata{ObjectPath: ".yatm/data/3.tar.zst", OffsetBytes: 4}, 14, true},
		{onVolume, &TarMetadata{ObjectPath: ".yatm/data/2.tar.zst"}, 0, false},
		{nil, &TarMetadata{TapeFile: 2}, 0, false},
	} {
		offset, known := test.member.DataAreaOffset(test.copy)
		require.Equal(t, test.known, known, "%v", test.copy)
		if known {
			require.Equal(t, test.want, offset, "%v", test.copy)
		}
	}
}
