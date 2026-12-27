package library

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const gigabyte = 1_000_000_000

func createTestTape(t *testing.T, lib *Library, barcode string, writes ...*entity.TapeWrite) *Media {
	t.Helper()
	profile := entity.NewTapeProfile(nil, "key-"+barcode)
	profile.TapeWrites = writes
	media, err := lib.CreateMedia(context.Background(), &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: barcode, Name: "Tape " + barcode, Profile: profile})
	require.NoError(t, err)
	return media
}

func TestJudgeTapeWrite(t *testing.T) {
	good, above, unknown := entity.TapeWriteQuality_TAPE_WRITE_QUALITY_GOOD, entity.TapeWriteQuality_TAPE_WRITE_QUALITY_ABOVE_LIMIT,
		entity.TapeWriteQuality_TAPE_WRITE_QUALITY_UNKNOWN
	percent := func(value float64) *float64 { return &value }
	for name, test := range map[string]struct {
		data, used, written, rewritten, failed *uint64
		rewrittenPercent, extraPercent         *float64
		quality                                entity.TapeWriteQuality
	}{
		"nothing reported":   {quality: unknown},
		"one not written":    {data: proto.Uint64(100 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(400), failed: proto.Uint64(1), rewrittenPercent: percent(1), quality: above},
		"short, one lost":    {data: proto.Uint64(gigabyte), failed: proto.Uint64(1), quality: above},
		"all written":        {data: proto.Uint64(100 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(400), failed: proto.Uint64(0), rewrittenPercent: percent(1), quality: good},
		"exactly the limit":  {data: proto.Uint64(100 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(2_000), rewrittenPercent: percent(5), quality: good},
		"just above":         {data: proto.Uint64(100 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(2_001), rewrittenPercent: percent(5.0025), quality: above},
		"no rewrites":        {data: proto.Uint64(100 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(0), rewrittenPercent: percent(0), quality: good},
		"capacity alone":     {data: proto.Uint64(100 * gigabyte), used: proto.Uint64(109 * gigabyte), extraPercent: percent(9), quality: above},
		"capacity at limit":  {data: proto.Uint64(100 * gigabyte), used: proto.Uint64(105 * gigabyte), extraPercent: percent(5), quality: good},
		"rewrites decide":    {data: proto.Uint64(100 * gigabyte), used: proto.Uint64(109 * gigabyte), written: proto.Uint64(40_000), rewritten: proto.Uint64(400), rewrittenPercent: percent(1), extraPercent: percent(9), quality: good},
		"just enough data":   {data: proto.Uint64(10 * gigabyte), written: proto.Uint64(4_000), rewritten: proto.Uint64(400), rewrittenPercent: percent(10), quality: above},
		"too little data":    {data: proto.Uint64(10*gigabyte - 1), written: proto.Uint64(4_000), rewritten: proto.Uint64(400), rewrittenPercent: percent(10), quality: unknown},
		"no data size":       {written: proto.Uint64(40_000), rewritten: proto.Uint64(4_000), rewrittenPercent: percent(10), quality: unknown},
		"nothing written":    {data: proto.Uint64(0), used: proto.Uint64(0), written: proto.Uint64(0), rewritten: proto.Uint64(0), quality: unknown},
		"less used than put": {data: proto.Uint64(100 * gigabyte), used: proto.Uint64(99 * gigabyte), extraPercent: percent(0), quality: good},
	} {
		t.Run(name, func(t *testing.T) {
			verdict := JudgeTapeWrite(&entity.TapeWrite{DataBytes: test.data, UsedBytes: test.used, WrittenDataSets: test.written, RewrittenDataSets: test.rewritten,
				FailedDataSets: test.failed})
			require.Equal(t, TapeWriteVerdict{RewrittenPercent: test.rewrittenPercent, ExtraCapacityPercent: test.extraPercent, Quality: test.quality}, verdict)
		})
	}
}

// drivenWrite is a write of 100 GB at a time in seconds with a share of rewritten data sets in percent.
func drivenWrite(at int64, drive string, percent uint64) *entity.TapeWrite {
	return &entity.TapeWrite{WrittenAtNs: at * int64(time.Second), JobId: at, DriveSerial: drive, DataBytes: proto.Uint64(100 * gigabyte),
		WrittenDataSets: proto.Uint64(40_000), RewrittenDataSets: proto.Uint64(400 * percent)}
}

func TestTapeWritesAreKeptWithTheTape(t *testing.T) {
	_, lib := newTestLibrary(t)
	first, second := createTestTape(t, lib, "AAA001"), createTestTape(t, lib, "BBB001")
	disk, err := lib.CreateMedia(t.Context(), &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "disk", Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	for _, write := range []struct {
		media *Media
		at    int64
		drive string
	}{{first, 1, "D1"}, {second, 2, "D1"}, {first, 3, "D2"}, {first, 4, "D1"}} {
		require.NoError(t, lib.AddTapeWrite(t.Context(), write.media.ID, drivenWrite(write.at, write.drive, 1)))
	}
	require.Error(t, lib.AddTapeWrite(t.Context(), disk.ID, drivenWrite(1, "D1", 1)))
	require.Error(t, lib.AddTapeWrite(t.Context(), 99, drivenWrite(1, "D1", 1)))
	jobs := func(mediaID, limit, offset int64) (ids []int64, more bool) {
		writes, more, err := lib.ListTapeWrites(t.Context(), mediaID, limit, offset)
		require.NoError(t, err)
		for _, write := range writes {
			ids = append(ids, write.JobId)
		}
		return ids, more
	}

	// Each Tape lists its own writes, newest first and in pages; another Media has none.
	for _, page := range []struct {
		media, limit, offset int64
		jobs                 []int64
		more                 bool
	}{
		{media: first.ID, jobs: []int64{4, 3, 1}}, {media: second.ID, jobs: []int64{2}}, {media: disk.ID},
		{media: first.ID, limit: 2, jobs: []int64{4, 3}, more: true}, {media: first.ID, limit: 2, offset: 2, jobs: []int64{1}}, {media: first.ID, offset: 3},
	} {
		ids, more := jobs(page.media, page.limit, page.offset)
		require.Equal(t, page.jobs, ids, "%+v", page)
		require.Equal(t, page.more, more, "%+v", page)
	}
	for _, bounds := range [][2]int64{{-1, 0}, {201, 0}, {1, -1}} {
		_, _, err := lib.ListTapeWrites(t.Context(), first.ID, bounds[0], bounds[1])
		require.ErrorIs(t, err, ErrInvalidPage)
	}

	// The rest of the record stays as it was, and a backup carries the history into an empty Library.
	stored, err := lib.GetMedia(t.Context(), first.ID)
	require.NoError(t, err)
	require.True(t, stored.Profile.SameMedia(first.Profile))
	require.Equal(t, first.Name, stored.Name)
	var backup bytes.Buffer
	require.NoError(t, lib.Export(t.Context(), &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))
	_, restored := newTestLibrary(t)
	require.NoError(t, restored.Import(t.Context(), &backup, false))
	media, err := restored.GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "AAA001")
	require.NoError(t, err)
	require.True(t, proto.Equal(stored.Profile, media.Profile), "%v", media.Profile)

	// Deleting the Tape ends its history.
	_, err = lib.DeleteMedia(t.Context(), false, first.ID)
	require.NoError(t, err)
	_, _, err = lib.ListTapeWrites(t.Context(), first.ID, 0, 0)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	ids, _ := jobs(second.ID, 0, 0)
	require.Equal(t, []int64{2}, ids)
}
