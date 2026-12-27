package media

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func logValue(size int, value uint64) []byte {
	data := binary.BigEndian.AppendUint64(nil, value)
	return data[8-size:]
}

// ltfsAttributes stands in for a mounted LTFS that gives these attributes.
type ltfsAttributes map[string]string

func (a ltfsAttributes) read(name string, limit int) ([]byte, error) {
	value, ok := a[name]
	if !ok || len(value) > limit {
		return nil, errors.New("no data available")
	}
	return []byte(value), nil
}

func ltfsReporter(vendor string, attributes ltfsAttributes, reports *[]*TapeWriteReport) *ltfsWriteReporter {
	attempt := &Attempt{JobID: 7, TapeWritten: func(report *TapeWriteReport) { *reports = append(*reports, report) }}
	reporter := &ltfsWriteReporter{attempt: attempt, vendor: vendor, serial: "DRV1", read: attributes.read, now: time.Now}
	reporter.available, _ = reporter.availableBytes()
	return reporter
}

// TestLTFSWriteReport reads a drive that compresses: the data is what reached the tape, so its share of the
// capacity is not negative although the files are larger.
func TestLTFSWriteReport(t *testing.T) {
	const files, compressed = 200_000_000_000, 100_000_000_000
	attributes := ltfsAttributes{"ltfs.mediaDataPartitionAvailableSpace": "1400000"}
	var reports []*TapeWriteReport
	reporter := ltfsReporter("HP      ", attributes, &reports)

	// The write takes 97,000 MiB, 101.7 GB.
	attributes["ltfs.mediaDataPartitionAvailableSpace"] = "1303000"
	attributes["ltfs.mediaStorageAlert"] = "0x0000000000080000"
	attributes["ltfs.vendor.IBM.logPage.0C.00"] = string(tapetest.LogPage(0x0c, map[uint16][]byte{0: logValue(8, files), 1: logValue(8, compressed), 4: logValue(4, 9), 0x100: logValue(8, 0)}))
	attributes["ltfs.vendor.IBM.logPage.02.00"] = string(tapetest.LogPage(0x02, map[uint16][]byte{3: logValue(4, 41), 5: logValue(4, 41_000), 6: logValue(4, 0)}))
	attributes["ltfs.vendor.IBM.logPage.34.00"] = string(tapetest.LogPage(0x34, map[uint16][]byte{0: logValue(2, 2)}))
	reporter.report()
	require.Len(t, reports, 1)
	require.NoError(t, reports[0].Missed)
	require.Equal(t, uint64(2), *reports[0].Repositions)
	write := reports[0].Write
	require.NotZero(t, write.WrittenAtNs)
	write.WrittenAtNs = 0
	require.True(t, proto.Equal(&entity.TapeWrite{JobId: 7, DriveSerial: "DRV1", DataBytes: proto.Uint64(compressed), UsedBytes: proto.Uint64(97_000 << 20),
		WrittenDataSets: proto.Uint64(41_000), RewrittenDataSets: proto.Uint64(41), FailedDataSets: proto.Uint64(0),
		AlertFlags: proto.Uint64(1 << 19), CleaningRequired: proto.Bool(false)}, write), "%v", write)
	require.Greater(t, *write.UsedBytes, *write.DataBytes)
}

// TestLTFSWriteReportOfAnotherLTFS covers an LTFS without the vendor attributes, such as its file backend: the
// report holds what is known and names the rest.
func TestLTFSWriteReportOfAnotherLTFS(t *testing.T) {
	var reports []*TapeWriteReport
	ltfsReporter("", ltfsAttributes{"ltfs.mediaDataPartitionAvailableSpace": "none"}, &reports).report()
	require.Len(t, reports, 1)
	require.ErrorContains(t, reports[0].Missed, "is not a number")
	require.ErrorContains(t, reports[0].Missed, "no data available")
	reports[0].Write.WrittenAtNs = 0
	require.True(t, proto.Equal(&entity.TapeWrite{JobId: 7, DriveSerial: "DRV1"}, reports[0].Write), "%v", reports[0].Write)

	// Without a listener the mounted LTFS is left alone.
	(&ltfsWriteReporter{attempt: new(Attempt), read: func(string, int) ([]byte, error) { t.Fatal("LTFS was asked"); return nil, nil }}).report()
}

// TestLTFSWriteReportLeavesASilentDrive covers a drive that stopped answering: LTFS waits a minute for each query and
// then gives the error it also has for an attribute it lacks, so only the first one is waited for.
func TestLTFSWriteReportLeavesASilentDrive(t *testing.T) {
	var reports []*TapeWriteReport
	reporter := ltfsReporter("HP", ltfsAttributes{}, &reports)
	clock, asked := time.Unix(0, 0), 0
	reporter.now = func() time.Time { return clock }
	reporter.read = func(string, int) ([]byte, error) {
		asked++
		clock = clock.Add(time.Minute)
		return nil, errors.New("input/output error")
	}
	reporter.report()
	require.Equal(t, 1, asked)
	require.Len(t, reports, 1)
	require.ErrorContains(t, reports[0].Missed, "input/output error")
}
