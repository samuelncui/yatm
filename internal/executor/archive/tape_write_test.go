//go:build linux || darwin

package archive_test

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func logValue(size int, value uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, value)[8-size:]
}

// counterDrive loads a cartridge into an HP drive that reports, for each Tape file on it, 20 GB of tape, and for
// the write since the last LOAD 19 GB of data, 8,000 data sets and 80 rewritten ones.
func (l *seriesLab) counterDrive(barcode string) *tapetest.Drive {
	l.t.Helper()
	drive := l.load(barcode)
	drive.Vendor = "HP"
	drive.LogPage = func(page byte) []byte {
		files := uint64(0)
		for _, record := range drive.Records {
			if record.Mark {
				files++
			}
		}
		switch page {
		case 0x0c:
			return tapetest.LogPage(page, map[uint16][]byte{0: logValue(8, 1), 1: logValue(8, 19_000_000_000), 4: logValue(4, files*20_000),
				5: logValue(4, 1_500_000), 0x100: logValue(8, 0)})
		case 0x02:
			return tapetest.LogPage(page, map[uint16][]byte{3: logValue(4, 80), 5: logValue(4, 8_000), 6: logValue(4, 0)})
		case 0x34:
			return tapetest.LogPage(page, map[uint16][]byte{0: logValue(2, 4)})
		case 0x2e:
			return tapetest.LogPage(page, map[uint16][]byte{1: {0}, 7: {1}, 64: {0}})
		}
		return nil
	}
	return drive
}

// tapeWrites lists the writes to a Tape, newest first.
func (l *seriesLab) tapeWrites(barcode string) []*entity.TapeWriteReport {
	l.t.Helper()
	media, err := l.lib.GetMediaByIdentity(l.t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, barcode)
	require.NoError(l.t, err)
	require.NotNil(l.t, media, barcode)
	reply, err := l.media.ListTapeWrites(l.t.Context(), &entity.ListTapeWritesRequest{Id: media.ID})
	require.NoError(l.t, err)
	require.False(l.t, reply.HasMore)
	return reply.Reports
}

// writeLines returns the lines of the Job log that report the end of a Tape write.
func (l *seriesLab) writeLines(id int64) (lines []string) {
	for line := range strings.Lines(l.log(id)) {
		if strings.Contains(line, "Tape write ended") {
			lines = append(lines, line)
		}
	}
	return lines
}

// TestTapeWriteReports follows one tar Tape through a FORMAT, an APPEND and its deletion: each write keeps what
// the drive counted, every view shows the same, and a Restore frozen in between still accepts the Tape.
func TestTapeWriteReports(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	drive := l.counterDrive("WRT001")
	var commands []string
	l.onCommand = func(_ string, command tape.Command) func(*tape.Response, *error) {
		commands = append(commands, fmt.Sprintf("%02x%02x", command.CDB[0], command.CDB[2]&0x3f))
		return nil
	}
	first := l.archive(300 * kib)
	l.complete(first, tapeTarget("WRT001", 0))

	// The queries stand between the data and the unload, once each; they neither read, write nor move the tape.
	end := len(commands) - 1
	for commands[end] != "1b00" {
		end--
	}
	filemark := end
	for !strings.HasPrefix(commands[filemark], "10") {
		filemark--
	}
	var queries []string
	for _, command := range commands[filemark+1 : end] {
		require.NotContains(t, []string{"08", "0a", "11", "2b", "92", "01"}, command[:2], "%v", commands[filemark:end])
		if command[:2] == "4d" {
			queries = append(queries, command[2:])
		}
	}
	require.Equal(t, []string{"0c", "02", "34", "2e"}, queries)
	l.onCommand = nil

	output := filepath.Join(l.root, "restored")
	require.NoError(t, os.Mkdir(output, 0o755))
	location, err := l.locations.Create(t.Context(), &entity.CreateLocationRequest{Location: &entity.Location{Name: "Restored", RootPath: output, RestoreTarget: true}})
	require.NoError(t, err)
	restore, err := l.restores.Create(t.Context(), &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		Destination: &entity.RestoreDestination{LocationId: location.Location.Id},
		Selections:  []*entity.FileSelection{{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: 0}}, Scope: entity.FileScope_FILE_SCOPE_ALL}},
	}})
	require.NoError(t, err)
	l.ready(restore.Job.Id)
	second := l.archive(200 * kib)
	l.complete(second, appendTo(tapeTarget("WRT001", 0)))
	require.Equal(t, 2, drive.Unloads)

	media, err := l.lib.GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "WRT001")
	require.NoError(t, err)
	want := func(job int64) *entity.TapeWrite {
		return &entity.TapeWrite{JobId: job, DriveSerial: "SN1", DataBytes: proto.Uint64(19_000_000_000), UsedBytes: proto.Uint64(20_000_000_000),
			WrittenDataSets: proto.Uint64(8_000), RewrittenDataSets: proto.Uint64(80), FailedDataSets: proto.Uint64(0),
			AlertFlags: proto.Uint64(1 << 6), CleaningRequired: proto.Bool(false)}
	}
	reports := l.tapeWrites("WRT001")
	require.Len(t, reports, 2)
	require.Greater(t, reports[0].Write.WrittenAtNs, reports[1].Write.WrittenAtNs)
	for index, job := range []int64{second, first} {
		report := reports[index]
		require.Equal(t, 1.0, report.GetRewrittenPercent())
		require.InDelta(t, 5.26, report.GetExtraCapacityPercent(), 0.01)
		require.Equal(t, entity.TapeWriteQuality_TAPE_WRITE_QUALITY_GOOD, report.Quality)
		require.Equal(t, []string{"Media life"}, report.Alerts)
		report.Write.WrittenAtNs = 0
		require.True(t, proto.Equal(want(job), report.Write), "%v", report.Write)

		// The Job log has the same numbers and the same verdict.
		lines := l.writeLines(job)
		require.Len(t, lines, 1)
		for _, field := range []string{"barcode=WRT001", "drive_serial=SN1", "data_bytes=19000000000", "used_bytes=20000000000", "written_data_sets=8000",
			"rewritten_data_sets=80", "failed_data_sets=0", "rewritten_percent=1.0", "extra_capacity_percent=5.3", "quality=good", "repositions_per_100mb=4",
			`alerts="Media life"`, "cleaning_required=false", "level=info"} {
			require.Contains(t, lines[0], field)
		}
	}

	// Media responses leave the records to their own listing.
	listed, err := l.media.List(t.Context(), &entity.ListMediaRequest{Param: &entity.ListMediaRequest_List{List: &entity.MediaFilter{}}})
	require.NoError(t, err)
	require.Empty(t, listed.Media[0].Profile.TapeWrites)
	for _, limit := range []int64{0, 201} {
		_, err := l.media.ListTapeWrites(t.Context(), &entity.ListTapeWritesRequest{Id: media.ID, Limit: &limit})
		require.Equal(t, codes.InvalidArgument, status.Code(err), "limit=%d", limit)
	}

	// The Restore froze the Tape's profile before the APPEND and reads it all the same.
	l.load("WRT001")
	_, err = l.restores.RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: restore.Job.Id, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: labTape}})
	require.NoError(t, err)
	job := l.wait(restore.Job.Id)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)

	// The history belongs to the Tape: it outlives the Job and ends with the Media record.
	_, err = l.jobs.Delete(t.Context(), &entity.DeleteJobsRequest{Ids: []int64{first}})
	require.NoError(t, err)
	require.Len(t, l.tapeWrites("WRT001"), 2)
	_, err = l.media.Delete(t.Context(), &entity.DeleteMediaRequest{Ids: []int64{media.ID}})
	require.NoError(t, err)
	_, err = l.media.ListTapeWrites(t.Context(), &entity.ListTapeWritesRequest{Id: media.ID})
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Len(t, l.writeLines(second), 1)
}

// TestTapeWriteReportsNeverFailAnArchive lets each query of the drive fail: the Archive completes, and only what
// that query would have told is unknown.
func TestTapeWriteReportsNeverFailAnArchive(t *testing.T) {
	unsupported := tapetest.Sense(5, 0, 0, 0)
	unsupported[12] = 0x24
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	number := 0
	for name, failure := range map[string]tape.Response{
		"unsupported": {Completed: true, Status: 2, Residual: tape.MaxQueryBytes, Sense: unsupported},
		"garbage":     {Completed: true, Residual: tape.MaxQueryBytes - 7},
		"timeout":     {Completed: true, HostStatus: 3},
	} {
		for _, page := range []byte{0x0c, 0x02, 0x34, 0x2e} {
			t.Run(fmt.Sprintf("%s %02x", name, page), func(t *testing.T) {
				number++
				barcode := fmt.Sprintf("FLT%03d", number)
				l.counterDrive(barcode).LogFailure = map[byte]tape.Response{page: failure}
				id := l.archive(100 * kib)
				l.complete(id, tapeTarget(barcode, 0))
				require.Empty(t, l.pending(id))

				reports := l.tapeWrites(barcode)
				require.Len(t, reports, 1)
				write := reports[0].Write
				require.Equal(t, page == 0x0c, write.DataBytes == nil)
				require.Equal(t, page == 0x0c, write.UsedBytes == nil)
				require.Equal(t, page == 0x0c, write.CleaningRequired == nil)
				require.Equal(t, page == 0x02 || page == 0x0c && name == "timeout", write.WrittenDataSets == nil)
				require.Equal(t, page == 0x2e || name == "timeout", write.AlertFlags == nil)
				lines := l.writeLines(id)
				require.Len(t, lines, 1)
				require.Contains(t, lines[0], "level=info")
				require.Contains(t, lines[0], fmt.Sprintf("read log page %02Xh failed", page))
			})
		}
	}

	// A drive without any of the pages reports only which drive it was.
	id := l.archive(100 * kib)
	l.complete(id, tapeTarget("FLT099", 0))
	reports := l.tapeWrites("FLT099")
	require.Len(t, reports, 1)
	require.Equal(t, entity.TapeWriteQuality_TAPE_WRITE_QUALITY_UNKNOWN, reports[0].Quality)
	reports[0].Write.WrittenAtNs = 0
	require.True(t, proto.Equal(&entity.TapeWrite{JobId: id, DriveSerial: "SN1"}, reports[0].Write), "%v", reports[0].Write)
}

// TestTapeWriteReportsOfASeries counts every write to a member, on both Tape formats, and to a closing Tape.
func TestTapeWriteReportsOfASeries(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("reports", 2, 1, 256*kib)
	l.counterDrive("SER001")
	formatted, appended, second := l.archive(100*kib), l.archive(100*kib), l.archive(300*kib)
	l.complete(formatted, tapeTarget("SER001", series.ID))
	l.complete(appended, appendTo(tapeTarget("SER001", 0)))
	l.complete(second, ltfsTarget("SER002", series.ID))
	l.counterDrive("CLO001")
	closing := l.closeJob(series.ID)
	l.complete(closing, tapeTarget("CLO001", 0))

	for index, member := range l.members(series.ID) {
		require.Len(t, member.Profile.TapeWrites, []int{2, 1, 1}[index], member.Identity)
	}
	for _, id := range []int64{formatted, appended, second, closing} {
		require.Len(t, l.writeLines(id), 1)
	}
	l.requireClosed(series.ID)
	l.verify(series.ID)
}

// TestTapeWriteThatPublishesNothing covers a FORMAT that fails before its first file is whole: the drive is still
// asked, but no Media keeps the report, so it stays in the Job log.
func TestTapeWriteThatPublishesNothing(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	l.counterDrive("NIL001")
	id := l.archive(8 << 20)
	l.failWrite("NIL001", 5)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(id, tapeTarget("NIL001", 0)).Status)
	media, err := l.lib.GetMediaByIdentity(t.Context(), entity.MediaKind_MEDIA_KIND_TAPE, "NIL001")
	require.NoError(t, err)
	require.Nil(t, media)
	require.Len(t, l.writeLines(id), 1)
}

// TestTapeWriteReportsAParityAreaThatFails covers the parity of a member and of a closing Tape, which is written
// before the write has a Session: a worn Tape shows there too.
func TestTapeWriteReportsAParityAreaThatFails(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("worn", 2, 1, 256*kib)
	l.complete(l.archive(300*kib), tapeTarget("SER001", series.ID))
	l.settle()

	// The second member fails in its parity area, and nothing registers it.
	member := l.archive(100 * kib)
	l.counterDrive("SER002")
	l.failWrite("SER002", 5)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(member, tapeTarget("SER002", series.ID)).Status)
	l.onCommand = nil
	lines := l.writeLines(member)
	require.Len(t, lines, 1)
	require.Contains(t, lines[0], "written_data_sets=8000")
	require.Len(t, l.members(series.ID), 1)
	require.Equal(t, 1, l.tapes["SER002"].Unloads)

	// On LTFS a file stands where the directory of the series goes.
	target := ltfsTarget("SER003", series.ID)
	l.insert(target)
	cartridge := filepath.Join(l.root, "ltfs", "SER003")
	writeTransferScript(t, filepath.Join(l.root, "scripts", "SER003"), "mkfs", fmt.Sprintf(`find %[1]q -mindepth 1 -delete; touch %[1]q/%[2]s`, cartridge, entity.SeriesDirectory))
	_, err := l.archives.WriteMedia(t.Context(), &entity.WriteArchiveMediaRequest{Id: member, Target: target})
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.wait(member).Status)
	require.Len(t, l.writeLines(member), 2)
	require.Len(t, l.members(series.ID), 1)

	// So does the closing Tape, whose whole write is its parity area.
	closing := l.closeJob(series.ID)
	l.counterDrive("CLO001")
	l.failWrite("CLO001", 5)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(closing, tapeTarget("CLO001", 0)).Status)
	l.onCommand = nil
	require.Len(t, l.writeLines(closing), 1)
	require.Equal(t, 1, l.tapes["CLO001"].Unloads)
}

// TestLTFSAppendSendsTheDriveNothing keeps the drive to the scripts: a unit attention after a power cycle would
// make a native command's outcome unknown.
func TestLTFSAppendSendsTheDriveNothing(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	l.complete(l.archive(100*kib), ltfsTarget("LTO001", 0))
	id := l.archive(100 * kib)
	l.complete(id, appendTo(ltfsTarget("LTO001", 0)))
	require.Zero(t, l.ltfsDrive.Opens)
	require.Len(t, l.tapeWrites("LTO001"), 2)
}
