package tape_test

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func be(size int, value uint64) []byte {
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, value)
	return data[8-size:]
}

// writeCounterPages are the pages of an HP LTO-5 drive after it wrote 160 GB, with the counters and sizes
// of its manual (volume 3, LOG SENSE).
func writeCounterPages() map[byte][]byte {
	alerts := make(map[uint16][]byte)
	for flag := uint16(1); flag <= 64; flag++ {
		alerts[flag] = []byte{0}
	}
	alerts[2], alerts[20] = []byte{1}, []byte{1}
	return map[byte][]byte{
		0x0c: tapetest.LogPage(0x0c, map[uint16][]byte{0: be(8, 170_000_000_000), 1: be(8, 160_000_000_000), 2: be(8, 0), 3: be(8, 0),
			4: be(4, 174_400), 5: be(4, 1_500_000), 0x100: be(8, 1)}),
		0x02: tapetest.LogPage(0x02, map[uint16][]byte{0: be(4, 0), 1: be(4, 0), 2: be(4, 5_800), 3: be(4, 5_790), 4: be(4, 21_000),
			5: be(4, 66_600), 6: be(4, 10)}),
		0x34: tapetest.LogPage(0x34, map[uint16][]byte{0: be(2, 3), 1: be(2, 1300), 2: be(2, 1400), 3: be(2, 1300), 4: be(2, 1400)}),
		0x2e: tapetest.LogPage(0x2e, alerts),
	}
}

func openDrive(t *testing.T, fixture *tapetest.Drive) *tape.Device {
	t.Helper()
	identity, err := fixture.Resolve("/dev/nst0")
	require.NoError(t, err)
	transport, err := fixture.Open(identity)
	require.NoError(t, err)
	device, err := tape.NewDevice(t.Context(), identity, transport)
	require.NoError(t, err)
	fixture.LogQueries = nil
	return device
}

func TestWriteCountersOfAnHPDrive(t *testing.T) {
	fixture := tapetest.NewDrive()
	fixture.Vendor = "HP"
	pages := writeCounterPages()
	fixture.LogPage = func(page byte) []byte { return pages[page] }
	device := openDrive(t, fixture)

	counters, err := device.WriteCounters(t.Context())
	require.NoError(t, err)
	require.Equal(t, tape.WriteCounters{
		DataBytes: proto.Uint64(160_000_000_000), RecordedBytes: proto.Uint64(174_400_000_000),
		WrittenDataSets: proto.Uint64(66_600), RewrittenDataSets: proto.Uint64(5_790), FailedDataSets: proto.Uint64(10),
		AlertFlags: proto.Uint64(1<<1 | 1<<19), CleaningRequired: proto.Bool(true), Repositions: proto.Uint64(3),
	}, counters)
	require.Equal(t, []byte{0x0c, 0x02, 0x34, 0x2e}, fixture.LogQueries, "each page is asked once, the read-clearing one too")
	require.Equal(t, []string{"Write warning", "Clean now"}, tape.AlertNames(*counters.AlertFlags))
	require.Empty(t, tape.AlertNames(1<<9|1<<48), "a locked drive and a partitioned cartridge are ordinary")
	require.NoError(t, device.Finish(t.Context()))
}

// TestWriteCountersOfAnotherDrive covers a drive whose manual gives the write error page another meaning.
func TestWriteCountersOfAnotherDrive(t *testing.T) {
	fixture := tapetest.NewDrive()
	fixture.Vendor = "IBM"
	pages := writeCounterPages()
	fixture.LogPage = func(page byte) []byte { return pages[page] }
	device := openDrive(t, fixture)

	counters, err := device.WriteCounters(t.Context())
	require.NoError(t, err, "pages the drive is not asked for are no failure")
	require.Equal(t, []byte{0x0c, 0x2e}, fixture.LogQueries)
	require.NotNil(t, counters.DataBytes)
	require.Nil(t, counters.WrittenDataSets)
	require.Nil(t, counters.Repositions)

	// The size of the counter excludes the same meaning under an HP name.
	var other tape.WriteCounters
	require.NoError(t, other.Decode(0x02, tapetest.LogPage(0x02, map[uint16][]byte{3: be(4, 12), 5: be(6, 157_286_400), 6: be(4, 0)})))
	require.Equal(t, tape.WriteCounters{}, other)
	require.NoError(t, device.Finish(t.Context()))
}

// TestWriteCountersInRecordedPages decodes the frames an HP LTO-5 drive without a cartridge replies, except for the
// bytes it read before, and the same frames with the counts of a write filled in.
func TestWriteCountersInRecordedPages(t *testing.T) {
	recorded := map[byte]string{
		0x02: "02000038 0000600400000000 0001600400000000 0002600400000000 0003600400000000 0004600400000000 0005600400000000 0006600400000000",
		0x0c: "0c000064 000060080000000000000000 000160080000000000000000 000260080000000001000000 000360080000000001000000" +
			"00046004ffffffff 00056004ffffffff 00066004ffffffff 00076004ffffffff 0008600400000000 010040080000000000000000",
		0x34: "3400001e 000060020000 000160020000 000260020000 000360020000 000440020578",
	}
	var idle, written tape.WriteCounters
	for page, text := range recorded {
		data, err := hex.DecodeString(strings.ReplaceAll(text, " ", ""))
		require.NoError(t, err)
		require.NoError(t, idle.Decode(page, data))
		switch page {
		case 0x02:
			copy(data[4+3*8+4:], be(4, 5_790))
			copy(data[4+5*8+4:], be(4, 66_600))
		case 0x0c:
			copy(data[4+12+4:], be(8, 160_000_000_000))
			copy(data[4+4*12+4:], be(4, 174_400))
		}
		require.NoError(t, written.Decode(page, data))
	}
	require.Equal(t, tape.WriteCounters{
		DataBytes: proto.Uint64(0), WrittenDataSets: proto.Uint64(0), RewrittenDataSets: proto.Uint64(0), FailedDataSets: proto.Uint64(0),
		CleaningRequired: proto.Bool(false), Repositions: proto.Uint64(0),
	}, idle, "the capacity is all ones without a cartridge")
	require.Equal(t, uint64(160_000_000_000), *written.DataBytes)
	require.Equal(t, uint64(174_400_000_000), *written.RecordedBytes)
	require.Equal(t, uint64(66_600), *written.WrittenDataSets)
	require.Equal(t, uint64(5_790), *written.RewrittenDataSets)
}

func TestWriteCountersKeepUnknownValues(t *testing.T) {
	for name, test := range map[string]struct {
		page byte
		data []byte
		want tape.WriteCounters
		bad  bool
	}{
		"all ones":        {page: 0x0c, data: tapetest.LogPage(0x0c, map[uint16][]byte{1: be(8, math.MaxUint64), 4: be(4, math.MaxUint32)})},
		"other sizes":     {page: 0x0c, data: tapetest.LogPage(0x0c, map[uint16][]byte{1: be(4, 5), 4: be(8, 5), 0x100: {}})},
		"no parameters":   {page: 0x02, data: tapetest.LogPage(0x02, nil)},
		"no alerts":       {page: 0x2e, data: tapetest.LogPage(0x2e, nil)},
		"all ones, HP":    {page: 0x02, data: tapetest.LogPage(0x02, map[uint16][]byte{3: be(4, 1), 5: be(4, math.MaxUint32)})},
		"no cleaning":     {page: 0x0c, data: tapetest.LogPage(0x0c, map[uint16][]byte{0x100: be(8, 0)}), want: tape.WriteCounters{CleaningRequired: proto.Bool(false)}},
		"another page":    {page: 0x0c, data: tapetest.LogPage(0x02, nil), bad: true},
		"short header":    {page: 0x0c, data: []byte{0x0c, 0}, bad: true},
		"short page":      {page: 0x0c, data: tapetest.LogPage(0x0c, map[uint16][]byte{1: be(8, 5)})[:12], bad: true},
		"short parameter": {page: 0x0c, data: []byte{0x0c, 0, 0, 5, 0, 1, 0x60, 8, 0}, bad: true},
	} {
		t.Run(name, func(t *testing.T) {
			var counters tape.WriteCounters
			err := counters.Decode(test.page, test.data)
			require.Equal(t, test.bad, err != nil, "%v", err)
			require.Equal(t, test.want, counters)
		})
	}
}

// TestWriteCountersNeverSpoilTheDrive fails each query in the ways an optional one can: the others keep their
// values and the drive still unloads.
func TestWriteCountersNeverSpoilTheDrive(t *testing.T) {
	unsupported := tapetest.Sense(5, 0, 0, 0)
	unsupported[12] = 0x24
	for name, failure := range map[string]tape.Response{
		"unsupported": {Completed: true, Status: 2, Residual: 4096, Sense: unsupported},
		"garbage":     {Completed: true, Residual: 4096 - 7},
		"timeout":     {Completed: true, HostStatus: 3},
		"busy":        {Completed: true, Status: 8},
	} {
		for _, page := range []byte{0x0c, 0x02, 0x34, 0x2e} {
			t.Run(name+" "+string("0123456789abcdef"[page>>4])+string("0123456789abcdef"[page&15]), func(t *testing.T) {
				fixture := tapetest.NewDrive()
				fixture.Vendor = "HP"
				pages := writeCounterPages()
				fixture.LogPage = func(page byte) []byte { return pages[page] }
				device := openDrive(t, fixture)
				fixture.LogFailure = map[byte]tape.Response{page: failure}

				counters, err := device.WriteCounters(t.Context())
				require.ErrorContains(t, err, "read log page")
				switch page {
				case 0x0c:
					require.Nil(t, counters.DataBytes)
				case 0x02:
					require.Nil(t, counters.WrittenDataSets)
				case 0x34:
					require.Nil(t, counters.Repositions)
				case 0x2e:
					require.Nil(t, counters.AlertFlags)
				}
				if page != 0x0c {
					require.NotNil(t, counters.DataBytes)
				}
				if name == "timeout" || name == "busy" {
					require.Equal(t, page, fixture.LogQueries[len(fixture.LogQueries)-1], "a drive that does not answer is not asked again")
				} else {
					require.Len(t, fixture.LogQueries, 4)
				}

				// The unload that ends the write still runs.
				require.NoError(t, device.Finish(t.Context()))
				require.Equal(t, 1, fixture.Unloads)
			})
		}
	}
}

func TestWriteCountersStopAtAnUnknownOutcome(t *testing.T) {
	fixture := tapetest.NewDrive()
	fixture.LogPage = func(page byte) []byte { return writeCounterPages()[page] }
	device := openDrive(t, fixture)
	fixture.LogFailure = map[byte]tape.Response{0x0c: {Completed: true, HostStatus: 8}}
	_, err := device.WriteCounters(t.Context())
	require.ErrorIs(t, err, tape.ErrUncertain)
	require.Equal(t, []byte{0x0c}, fixture.LogQueries)
}
