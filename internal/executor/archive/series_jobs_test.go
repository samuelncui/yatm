//go:build linux || darwin

package archive_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/archive"
	_ "github.com/samuelncui/yatm/internal/executor/restore"
	_ "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const kib = 1 << 10

func TestSeriesMembersThroughArchiveJobs(t *testing.T) {
	// k + m + 1 members in a row reach the state in which each carries m parity shards of full groups.
	const k, m, shardSize = 2, 2, 256 * kib
	targets := map[string]func(l *seriesLab, number int, series int64) *entity.ArchiveMediaTarget{
		"tape": func(l *seriesLab, number int, series int64) *entity.ArchiveMediaTarget {
			return tapeTarget(fmt.Sprintf("SER%03d", number), series)
		},
		"ltfs": func(l *seriesLab, number int, series int64) *entity.ArchiveMediaTarget {
			return ltfsTarget(fmt.Sprintf("LTO%03d", number), series)
		},
		"volume": func(l *seriesLab, number int, series int64) *entity.ArchiveMediaTarget {
			return volumeSeriesTarget(l.blankDisk(fmt.Sprintf("disk%d", number)), series)
		},
		"disc": func(l *seriesLab, number int, series int64) *entity.ArchiveMediaTarget {
			return discTarget(l.disc(number-1), series, number%2 == 0)
		},
	}
	for kind, target := range targets {
		t.Run(kind, func(t *testing.T) {
			l := openSeriesLab(t, realDir(t, t.TempDir()))
			series := l.series("members", k, m, shardSize)
			for number := 1; number <= k+m+1; number++ {
				format := target(l, number, series.ID)
				l.complete(l.archive(200*kib, 0, 90*kib), format)

				// An APPEND names no series and continues the last member.
				if kind != "disc" {
					l.complete(l.archive(30*kib+number), appendTo(format))
				}
				member := l.last(series.ID)
				require.EqualValues(t, number, *member.SeriesNumber)
				require.False(t, sealed(member))
				require.Len(t, member.Profile.Series.DataObjects, map[bool]int{true: 1, false: 2}[kind == "disc"])

				// The first object is the Media header, which names the parity shards behind it.
				place := &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{TapeFile: 0}}
				if kind != "tape" {
					place = &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/header.tar.zst"}}
				}
				var header struct {
					SeriesNumber  string `json:"series_number"`
					MediaIdentity string `json:"media_identity"`
					Closing       bool
					ParityShards  []struct{ Group string } `json:"parity_shards"`
				}
				require.NoError(t, json.Unmarshal(packed(t, l.object(member, place))["header.json"], &header))
				require.Equal(t, fmt.Sprint(number), header.SeriesNumber)
				require.Equal(t, member.Identity, header.MediaIdentity)
				require.False(t, header.Closing)
				require.Len(t, header.ParityShards, min(m, number-1))
				shards, err := l.lib.ListParityShards(t.Context(), library.ParityShardFilter{MediaID: member.ID})
				require.NoError(t, err)
				require.Len(t, shards, min(m, number-1))
				for index, shard := range shards {
					require.EqualValues(t, number-len(shards)+index, shard.GroupNumber)
					if kind == "tape" {
						require.EqualValues(t, index+1, shard.Place.GetTapeFile())
					} else {
						require.Equal(t, fmt.Sprintf(".yatm/parity/%d-%d.tar.zst", shard.GroupNumber, shard.ShardIndex), shard.Place.GetPath())
					}

					// The file list has the files of every data shard, as a Library backup records them.
					lines := string(packed(t, l.object(member, shard.Place))["files.jsonl"])
					for _, source := range shard.DataShards.DataShards {
						require.Contains(t, lines, fmt.Sprintf(`"media_id":%d,`, source.MediaId))
					}
				}
				if kind == "tape" {
					require.EqualValues(t, len(shards)+1, member.Profile.Series.DataObjects[0].Place.GetTapeFile())
					continue
				}

				// Everything on a Media with files is below .yatm, and nothing temporary stays.
				root := l.mediaRoot(member)
				require.NoError(t, filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
					if err == nil && !entry.IsDir() {
						require.True(t, strings.HasPrefix(filename, filepath.Join(root, ".yatm")+"/"), filename)
						require.NotContains(t, filename, ".tmp")
					}
					return err
				}))
			}
			require.Equal(t, k+1, l.verify(series.ID), "all but the last m groups have every parity shard on Media")
		})
	}
}

func TestSeriesChoiceIsRefusedWhereItCannotApply(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("choice", 2, 1, 256*kib)
	id := l.archive(10 * kib)
	refuse := func(change func(*entity.ArchiveMediaTarget), code codes.Code, message string) {
		t.Helper()
		target := tapeTarget("SER001", series.ID)
		change(target)
		l.load(target.Identity)
		_, err := l.archives.WriteMedia(t.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
		require.Equal(t, code, status.Code(err), "%v", err)
		require.ErrorContains(t, err, message)
	}

	// A series belongs to a new Media; the request itself says when it is not one.
	refuse(func(target *entity.ArchiveMediaTarget) {
		target.Mode, target.Profile = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, nil
	}, codes.InvalidArgument, "only a FORMAT chooses a Media series")
	refuse(func(target *entity.ArchiveMediaTarget) { target.SeriesId = proto.Int64(0) }, codes.InvalidArgument, "must be positive")

	// What depends on the records and the disks fails the attempt with its reason, before the Tape changes.
	fail := func(target *entity.ArchiveMediaTarget, message string) {
		t.Helper()
		job := l.write(id, target)
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
		require.Contains(t, job.Error, message)
		require.Zero(t, len(l.tapes[target.Identity].Records), "nothing was formatted")
		require.Empty(t, l.members(series.ID))
	}
	fail(tapeTarget("SER001", 99), "get Media series failed, id=99")
	// Each change of the configured directories is a restart of the service.
	data, parity := filepath.Join(l.root, "scratch/data"), filepath.Join(l.root, "scratch/parity")
	configure := func(data, parity string) {
		t.Helper()
		l = l.reopen(func(paths *executor.Paths) { paths.DataShardScratch, paths.ParityShardScratch = data, parity })
	}
	configure("", parity)
	fail(tapeTarget("SER001", series.ID), "the data-shard scratch directory is not configured, set paths.data_shard_scratch in config.yaml")
	configure(data, "")
	fail(tapeTarget("SER001", series.ID), "the parity-shard scratch directory is not configured, set paths.parity_shard_scratch in config.yaml")
	configure(data, parity)
	unmounted := parity + "-unmounted"
	require.NoError(t, os.Rename(parity, unmounted))
	fail(tapeTarget("SER001", series.ID), "read a scratch directory failed")
	require.NoError(t, os.Rename(unmounted, parity))

	// A shard size that no disk has room for refuses the write, which needs all of a data area at once.
	huge := l.series("huge", 2, 1, 1<<50)
	fail(tapeTarget("SER001", huge.ID), "not enough free space in a scratch directory")
	l.complete(id, tapeTarget("SER001", series.ID))
	l.verify(series.ID)
}

func TestSeriesDefaultForTheNextMedia(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	older, newer := l.series("older", 1, 1, 256*kib), l.series("newer", 1, 1, 256*kib)
	defaultOf := func(id int64) int64 { return l.progress(id).GetDefaultSeriesId() }

	// Without a written series there is no default; then a Job's first Media takes the one written last.
	id := l.archive(200*kib, 200*kib, 200*kib)
	require.Zero(t, defaultOf(id))
	l.complete(l.archive(kib), tapeTarget("OLD001", older.ID))
	require.Equal(t, older.ID, defaultOf(id))
	l.complete(l.archive(kib), tapeTarget("NEW001", newer.ID))
	require.Equal(t, newer.ID, defaultOf(id))

	// Later Media follow the Job's previous one, also after a restart.
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(id, tapeTarget("OLD002", older.ID)).Status)
	l.complete(l.archive(kib), tapeTarget("NEW002", newer.ID))
	require.Equal(t, older.ID, defaultOf(id))
	l = l.reopen()
	require.Equal(t, older.ID, l.progress(id).GetDefaultSeriesId())

	// A closed series is no default, and a completed Job has none.
	closing := l.closeJob(older.ID)
	l.complete(closing, tapeTarget("OLD003", 0))
	require.Nil(t, l.progress(id).DefaultSeriesId)
	require.Nil(t, l.progress(closing).DefaultSeriesId)
	require.Equal(t, newer.ID, l.progress(l.archive(kib)).GetDefaultSeriesId())

	// A Media outside a series makes none the default of the next one.
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(id, tapeTargetOfSize(l, "OUT001", 64*kib)).Status)
	require.Nil(t, l.progress(id).DefaultSeriesId)
}

// tapeTargetOfSize is a FORMAT outside a series of a cartridge that warns of its end after size bytes.
func tapeTargetOfSize(l *seriesLab, barcode string, size int) *entity.ArchiveMediaTarget {
	l.warnAfter(barcode, size/labRecord)
	return tapeTarget(barcode, 0)
}

func TestSeriesDataAreaEqualsItsMediaHoweverAWriteEnds(t *testing.T) {
	const k, m, shardSize = 2, 1, 512 * kib
	member := func(t *testing.T) (l *seriesLab, series *library.MediaSeries, target *entity.ArchiveMediaTarget) {
		// The member holds one finished object, so that each case shows what happens to the next one.
		l = openSeriesLab(t, realDir(t, t.TempDir()))
		series = l.series("ends", k, m, shardSize)
		target = tapeTarget("SER001", series.ID)
		l.complete(l.archive(100*kib), target)
		return l, series, appendTo(target)
	}

	t.Run("data area full", func(t *testing.T) {
		l, series, target := member(t)
		id := l.archive(300*kib, 300*kib, 600*kib, 5*kib)
		job := l.write(id, target)
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
		require.Contains(t, job.Error, "Media target has no space")
		require.Equal(t, []string{"file002", "file003"}, l.pending(id), "the write ends before the first file that does not fit")
		require.True(t, sealed(l.last(series.ID)))
		l.verify(series.ID)

		// A sealed member takes no more data, and the refusal says why.
		job = l.write(id, target)
		require.Contains(t, job.Error, `Media "SER001" is sealed in its series and takes no more data`)
		l.complete(id, tapeTarget("SER002", series.ID))
		l.verify(series.ID)
	})

	t.Run("early warning", func(t *testing.T) {
		// The Tape file is cut inside the second file, and everything the Tape took stays in the data area.
		l, series, target := member(t)
		l.warnAfter("SER001", 400*kib/labRecord)
		id := l.archive(200*kib, 400*kib)
		job := l.write(id, target)
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
		require.Equal(t, []string{"file001"}, l.pending(id))
		last := l.last(series.ID)
		require.True(t, sealed(last))
		require.Greater(t, last.Profile.Series.DataObjects[1].LengthBytes, int64(300*kib))
		l.verify(series.ID)
	})

	t.Run("cancellation", func(t *testing.T) {
		// The second file is longer than what the buffers hold, so the Tape takes it while it is read.
		l, _, _ := member(t)
		series := l.series("canceled", k, m, 32<<20)
		target := tapeTargetWithRecords("SER002", series.ID)
		id := l.archive(200*kib, 44<<20)
		l.onWrite("SER002", 4, func() { require.NoError(t, l.exe.Cancel(id)) })
		job := l.write(id, target)
		require.Equal(t, "Cancelled by the operator", job.Error)
		require.Equal(t, []string{"file001"}, l.pending(id))
		require.False(t, sealed(l.last(series.ID)), "a canceled member still takes data")
		l.verify(series.ID)
		l.onCommand = nil
		l.complete(id, appendTo(target))
		l.verify(series.ID)
	})

	t.Run("source failure", func(t *testing.T) {
		// The first file is longer than what the buffers hold, so the second one shrinks before it is read.
		// The voided file stays in the data area, but it is no copy.
		l, _, _ := member(t)
		series := l.series("voids", k, m, 32<<20)
		target := tapeTargetWithRecords("SER002", series.ID)
		id := l.archive(36<<20, 3<<20, 10*kib)
		shrinks := l.original(fmt.Sprintf("job%03d", l.jobCount), "file001")
		recorded := archive.SourcesRecorded(t, l.exe, id)
		l.onWrite("SER002", 2, func() {
			<-recorded
			require.NoError(t, os.Truncate(shrinks, 1<<20))
		})
		job := l.write(id, target)
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
		require.Equal(t, []string{"file001"}, l.pending(id))
		require.False(t, sealed(l.last(series.ID)))
		l.verify(series.ID)
	})

	t.Run("nothing published", func(t *testing.T) {
		// A drive failure publishes nothing: no data object, and the local data shards go back.
		l, series, target := member(t)
		id := l.archive(400 * kib)
		l.onCommand = func(_ string, command tape.Command) func(*tape.Response, *error) {
			if !isFilemark(command) {
				return nil
			}
			return func(response *tape.Response, _ *error) {
				response.Status, response.Sense = 2, tapetest.Sense(4, 0, 0, 0)
			}
		}
		job := l.write(id, target)
		l.onCommand = nil
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
		require.Len(t, l.pending(id), 1)
		require.Len(t, l.last(series.ID).Profile.Series.DataObjects, 1)
		require.False(t, sealed(l.last(series.ID)))
		l.verify(series.ID)

		// The next member counts the unused rest of this one as zeros.
		l.complete(id, tapeTarget("SER002", series.ID))
		require.True(t, sealed(l.members(series.ID)[0]))
		l.verify(series.ID)
	})

	t.Run("no space for the first file", func(t *testing.T) {
		// A member that is full before its first file records no object and is sealed all the same.
		l, series, target := member(t)
		id := l.archive(960 * kib)
		job := l.write(id, target)
		require.Contains(t, job.Error, "Media target has no space")
		last := l.last(series.ID)
		require.True(t, sealed(last))
		require.Len(t, last.Profile.Series.DataObjects, 1)
		l.verify(series.ID)
	})

	t.Run("scratch failure", func(t *testing.T) {
		// Without the local copy the write is worth nothing: the Tape ends normally, all files stay pending.
		// The failure of the second data shard shows during the write, or once it ended when it is short.
		for _, size := range []int64{512 * kib, 8 << 20} {
			l, _, _ := member(t)
			series := l.series("scratch", k, m, size)
			target := tapeTarget("SER002", series.ID)
			l.complete(l.archive(100*kib), target)
			id := l.archive(int(size), int(size/2))
			second := filepath.Join(l.root, "scratch", "data", fmt.Sprintf("series-%d", series.ID), "data-1-2")
			l.onWrite("SER002", 1, func() { require.NoError(t, os.Mkdir(second, 0o755)) })
			job := l.write(id, appendTo(target))
			require.Contains(t, job.Error, "write the local data shards of member 1 failed")
			require.NotContains(t, job.Error, "no space")
			require.Len(t, l.pending(id), 2)
			last := l.last(series.ID)
			require.Len(t, last.Profile.Series.DataObjects, 1)
			require.False(t, sealed(last))
			l.verify(series.ID)

			// The next write goes on where the record ends.
			l.complete(id, appendTo(target))
			l.verify(series.ID)
		}
	})

	t.Run("failed read-back", func(t *testing.T) {
		// Every copy on the Disc is damaged, so nothing is recorded; its parity area still makes it a member.
		l, series, _ := member(t)
		device := l.disc(0)
		require.NoError(t, os.WriteFile(device+".corrupt", nil, 0o644))
		id := l.archive(200 * kib)
		job := l.write(id, discTarget(device, series.ID, true))
		require.Contains(t, job.Error, "read-back did not confirm 1 written files")
		last := l.last(series.ID)
		require.EqualValues(t, 2, *last.SeriesNumber)
		require.Empty(t, last.Profile.Series.DataObjects)
		require.Len(t, l.pending(id), 1)
		l.verify(series.ID)
	})
}

// onWrite runs act once, before the WRITE of this number to the cartridge from now on.
func (l *seriesLab) onWrite(barcode string, number int, act func()) {
	writes := 0
	l.onCommand = func(loaded string, command tape.Command) func(*tape.Response, *error) {
		if loaded == barcode && isWrite(command) {
			if writes++; writes == number {
				act()
			}
		}
		return nil
	}
}

// warnAfter makes the cartridge report early warning at the WRITE of this number from now on.
func (l *seriesLab) warnAfter(barcode string, number int) {
	writes := 0
	l.onCommand = func(loaded string, command tape.Command) func(*tape.Response, *error) {
		if loaded != barcode || !isWrite(command) {
			return nil
		}
		if writes++; writes != number {
			return nil
		}
		return func(response *tape.Response, err *error) {
			if *err == nil {
				response.Status, response.Sense = 2, tapetest.Sense(0, 0x40, 2, 0)
			}
		}
	}
}

func TestSeriesWarnsAboutUnlikeMedia(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("mixed", 2, 1, 1<<20)
	first := l.archive(10 * kib)
	l.complete(first, tapeTarget("SER001", series.ID))
	for _, warning := range []string{"mixes Media kinds", "is not encrypted", "while the shard size"} {
		require.NotContains(t, l.log(first), warning, "one Tape of unknown capacity is like the series")
	}
	second := l.archive(10 * kib)
	l.complete(second, discTarget(l.disc(0), series.ID, false))
	log := l.log(second)
	require.Contains(t, log, "mixes Media kinds, this MEDIA_KIND_DISC and a MEDIA_KIND_TAPE")
	require.Contains(t, log, "this Media is not encrypted and exposes data that the encrypted Tapes")
	require.Contains(t, log, "this Media holds 1073741824 bytes, while the shard size")
	l.verify(series.ID)
}

func TestSeriesStartsComputingWhenAMemberIsSealed(t *testing.T) {
	// A full data shard never changes, so its group is computed at once. The group of the shard that an append
	// may still fill waits until the next member or closing seals the member.
	for _, trigger := range []string{"next member", "closing"} {
		t.Run(trigger, func(t *testing.T) {
			l := openSeriesLab(t, realDir(t, t.TempDir()))
			series := l.series("seal", 2, 1, 256*kib)
			l.complete(l.archive(300*kib), tapeTarget("SER001", series.ID))
			// The Job can end before the parity shard has its final name.
			require.Eventually(t, func() bool {
				local, err := filepath.Glob(filepath.Join(l.root, "scratch", "parity", "*", "parity-*"))
				return err == nil && len(local) == 1 && filepath.Base(local[0]) == "parity-1-1"
			}, time.Minute, time.Millisecond)
			if trigger == "closing" {
				l.complete(l.closeJob(series.ID), tapeTarget("SER002", 0))
			} else {
				l.complete(l.archive(kib), tapeTarget("SER002", series.ID))
			}
			require.True(t, sealed(l.members(series.ID)[0]))
			require.Len(t, l.members(series.ID), 2)
			l.verify(series.ID)
		})
	}
}

func TestSeriesTakesOneJobAtATime(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("held", 2, 1, 1<<20)
	first, second, append2 := l.archive(300*kib), l.archive(kib), l.archive(kib)
	device := l.blankDisk("other")

	// While the first Job writes its Tape, a second one is refused at once and told who writes.
	var refused, closing *entity.Job
	close := l.closeableAfter(series.ID)
	l.onWrite("SER001", 20, func() {
		refused = l.write(second, volumeSeriesTarget(device, series.ID))
		closing = close()
	})
	l.complete(first, tapeTarget("SER001", series.ID))
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, refused.Status)
	require.Contains(t, refused.Error, fmt.Sprintf("Media series is being written, series_id=%d job_id=%d", series.ID, first))
	require.Contains(t, closing.Error, "Media series is being written")

	// The holder's end frees the series.
	l.complete(append2, appendTo(tapeTarget("SER001", series.ID)))
	l.complete(second, volumeSeriesTarget(device, series.ID))
	l.verify(series.ID)
}

// closeableAfter returns a closing write to run once the series has a member.
func (l *seriesLab) closeableAfter(series int64) func() *entity.Job {
	return func() *entity.Job { return l.write(l.closeJob(series), volumeSeriesTarget(l.blankDisk("closing"), 0)) }
}

// closeJob creates a Job that closes a series and waits until it is ready for Media.
func (l *seriesLab) closeJob(series int64) int64 {
	l.t.Helper()
	created, err := l.archives.Create(l.t.Context(), &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{CloseSeriesId: &series}})
	require.NoError(l.t, err)
	l.ready(created.Job.Id)
	return created.Job.Id
}

func TestSeriesWaitsForParityWithoutADevice(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	const m = 100 // so many parity shards take a while to compute
	series := l.series("wait", 1, m, 4<<20)
	l.complete(l.archive(3<<20), tapeTargetWithRecords("SER001", series.ID))
	id := l.archive(kib)

	// Another holder keeps the drive, which the wait does not need.
	release, held := l.exe.Queue().TryAcquire(devicepkg.TapeKey("/sys/tar-fixture"))
	require.True(t, held)
	target := tapeTargetWithRecords("SER002", series.ID)
	phases := make(map[entity.JobPhase]*entity.StageProgress)
	observe := func(until entity.JobPhase) {
		t.Helper()
		runner, err := l.exe.GetJobRunner(t.Context(), id)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			// An attempt's admission reports QUEUED too; only the runner's own phase is the wait for the drive.
			leaseWait := runner.Phase() == entity.JobPhase_JOB_PHASE_QUEUED
			stage := l.progress(id).Progress.Stage
			if previous := phases[stage.Phase]; previous == nil || stage.Completed >= previous.Completed {
				phases[stage.Phase] = stage
			}
			return stage.Phase == until && (until != entity.JobPhase_JOB_PHASE_QUEUED || leaseWait)
		}, 30*time.Second, time.Millisecond)
	}
	l.start(id, target)
	observe(entity.JobPhase_JOB_PHASE_WAITING_FOR_PARITY)

	// A cancellation ends the wait, not the computation, and leaves the Tape as it was.
	require.NoError(t, l.exe.Cancel(id))
	require.Equal(t, "Cancelled by the operator", l.wait(id).Error)
	require.Empty(t, l.tapes["SER002"].Records)
	require.Len(t, l.members(series.ID), 1)
	progress, err := l.exe.SeriesComputation(series.ID)
	require.NoError(t, err)
	require.NotNil(t, progress, "the computation goes on")

	// The same write waits again, and asks for the drive only then.
	l.start(id, target)
	observe(entity.JobPhase_JOB_PHASE_QUEUED)
	waiting := phases[entity.JobPhase_JOB_PHASE_WAITING_FOR_PARITY]
	require.Equal(t, entity.ProgressUnit_PROGRESS_UNIT_BYTES, waiting.Unit)
	require.EqualValues(t, (1+m)*l.last(series.ID).Profile.Series.DataObjects[0].LengthBytes, waiting.GetTotal(), "one data shard is read and m parity shards are written")
	require.Empty(t, l.tapes["SER002"].Records)

	// The parity area is a phase of its own, which counts its payloads.
	var writing *entity.StageProgress
	l.onWrite("SER002", 5, func() { writing = l.progress(id).Progress.Stage })
	release()
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, l.wait(id).Status)
	require.Equal(t, entity.JobPhase_JOB_PHASE_WRITING_PARITY, writing.Phase)
	require.Equal(t, entity.ProgressUnit_PROGRESS_UNIT_BYTES, writing.Unit)
	require.Equal(t, l.members(series.ID)[0].Profile.Series.DataObjects[0].LengthBytes, writing.GetTotal())
	require.Positive(t, writing.Completed)
	require.LessOrEqual(t, writing.Completed, writing.GetTotal())
	l.verify(series.ID)

	// Closing computes without a device as well.
	id = l.closeJob(series.ID)
	release, held = l.exe.Queue().TryAcquire(devicepkg.TapeKey("/sys/tar-fixture"))
	require.True(t, held)
	defer release()
	l.start(id, tapeTargetWithRecords("CLO001", 0))
	observe(entity.JobPhase_JOB_PHASE_COMPUTING_PARITY)
	observe(entity.JobPhase_JOB_PHASE_QUEUED)
	require.Positive(t, phases[entity.JobPhase_JOB_PHASE_COMPUTING_PARITY].GetTotal())
	require.NoError(t, l.exe.Cancel(id))
	require.Equal(t, "Cancelled by the operator", l.wait(id).Error)
}

// tapeTargetWithRecords is a FORMAT with records of 512 KiB, for larger members.
func tapeTargetWithRecords(barcode string, series int64) *entity.ArchiveMediaTarget {
	target := tapeTarget(barcode, series)
	target.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(512 * kib)
	return target
}

func TestSeriesRegistersAMemberThatGetsNoFile(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("empty", 1, 1, 64<<20)
	l.complete(l.archive(200*kib), tapeTarget("SER001", series.ID))
	l.settle()
	local := filepath.Join(l.root, "scratch", "parity", fmt.Sprintf("series-%d", series.ID), "parity-1-1")
	id := l.archive(44 << 20) // longer than what the buffers hold, so it is still read when the first of it is written

	// The local parity shard stays until the Library holds the member; the drive sees it at every record.
	var early, present atomic.Int32
	l.onCommand = func(_ string, command tape.Command) func(*tape.Response, *error) {
		if !isWrite(command) && !isFilemark(command) {
			return nil
		}
		_, err := os.Stat(local)
		members, listErr := l.lib.ListSeriesMembers(context.Background(), series.ID)
		switch {
		case listErr == nil && len(members) == 1 && err != nil:
			early.Add(1)
		case listErr == nil && len(members) == 1:
			present.Add(1)
		case listErr == nil && len(members) == 2:
			// The parity area is recorded and the first data follows: now the original is gone.
			_ = l.exe.Cancel(id)
		}
		return nil
	}
	job := l.write(id, tapeTarget("SER002", series.ID))
	l.onCommand = nil
	require.Equal(t, "Cancelled by the operator", job.Error)
	require.Zero(t, early.Load())
	require.Positive(t, present.Load())
	require.NoFileExists(t, local)
	member := l.last(series.ID)
	require.EqualValues(t, 2, *member.SeriesNumber)
	require.Empty(t, member.Profile.Series.DataObjects)
	require.Len(t, l.pending(id), 1)

	// The member is the Job's previous Media, and an APPEND continues it.
	require.Equal(t, series.ID, l.progress(id).GetDefaultSeriesId())
	l.complete(id, appendTo(tapeTarget("SER002", series.ID)))
	l.verify(series.ID)
}

func TestSeriesRefusesAFileThatNoMemberTakes(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("small", 2, 1, 128*kib)

	// As the first pending file it refuses the write before the previous member is sealed or a Tape changes.
	l.complete(l.archive(10*kib), tapeTarget("SER001", series.ID))
	id := l.archive(300*kib, 10*kib)
	job := l.write(id, tapeTarget("SER002", series.ID))
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Contains(t, job.Error, "the file does not fit a member of the Media series")
	require.Contains(t, job.Error, "file000\" size=307200 series=\"small\" data_area=262144 bytes")
	require.Empty(t, l.tapes["SER002"].Records)
	require.False(t, sealed(l.last(series.ID)))
	job = l.write(id, appendTo(tapeTarget("SER001", series.ID)))
	require.Contains(t, job.Error, "the file does not fit a member of the Media series")
	require.False(t, sealed(l.last(series.ID)))

	// Behind files that fit, it ends the write like a full Media. Outside the series it is an ordinary file.
	later := l.archive(20*kib, 300*kib)
	job = l.write(later, appendTo(tapeTarget("SER001", series.ID)))
	require.Contains(t, job.Error, "Media target has no space")
	require.Equal(t, []string{"file001"}, l.pending(later))
	require.True(t, sealed(l.last(series.ID)))
	l.verify(series.ID)
	l.complete(later, tapeTarget("OUT001", 0))
}

func TestSeriesGoesOnAfterALostMember(t *testing.T) {
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("lost", 2, 1, 256*kib)
	l.complete(l.archive(300*kib), tapeTarget("SER001", series.ID))
	l.complete(l.archive(200*kib), tapeTarget("SER002", series.ID))
	remove := func(ids ...int64) *entity.DeleteMediaResponse {
		t.Helper()
		reply, err := l.media.Delete(t.Context(), &entity.DeleteMediaRequest{Ids: ids})
		require.NoError(t, err)
		return reply
	}

	// Losing the member while a Job writes it lets nothing more be recorded for it.
	id := l.archive(100 * kib)
	l.onWrite("SER002", 10, func() { require.EqualValues(t, 1, remove(l.last(series.ID).ID).LostMediaCount) })
	job := l.write(id, appendTo(tapeTarget("SER002", series.ID)))
	require.Contains(t, job.Error, "is sealed or lost and takes no data")
	require.Len(t, l.pending(id), 1)
	lost := l.last(series.ID)
	require.True(t, lost.Profile.Series.Lost)
	require.Len(t, lost.Profile.Series.DataObjects, 1)

	// It takes no more data; the next member seals it, and its data shards still give their parity.
	job = l.write(id, appendTo(tapeTarget("SER002", series.ID)))
	require.Contains(t, job.Error, `Media "SER002" is marked lost and takes no more data`)
	l.complete(id, tapeTarget("SER003", series.ID))
	require.True(t, sealed(l.members(series.ID)[1]))
	l.verify(series.ID)

	// All members together go for good, but not while a Job writes the series.
	var ids []int64
	for _, member := range l.members(series.ID) {
		ids = append(ids, member.ID)
	}
	l.onWrite("SER003", 5, func() {
		_, err := l.media.Delete(t.Context(), &entity.DeleteMediaRequest{Ids: ids})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
	})
	l.complete(l.archive(kib*50), appendTo(tapeTarget("SER003", series.ID)))
	l.settle()
	reply := remove(ids...)
	require.EqualValues(t, 3, reply.MediaCount)
	require.Zero(t, reply.LostMediaCount)
	require.Empty(t, l.members(series.ID))
	entries, err := os.ReadDir(filepath.Join(l.root, "scratch", "data"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestSeriesMembersAreReadLikeOtherMedia(t *testing.T) {
	// The Library places every copy in its data object, where a Restore and a Media Scan find it on each
	// kind of Media.
	for _, kind := range []string{"tape", "ltfs", "volume", "disc"} {
		t.Run(kind, func(t *testing.T) {
			l := openSeriesLab(t, realDir(t, t.TempDir()))
			series := l.series("restored", 2, 1, 1<<20)
			target := map[string]*entity.ArchiveMediaTarget{
				"tape": tapeTarget("SER001", series.ID), "ltfs": ltfsTarget("SER001", series.ID),
				"volume": volumeSeriesTarget(l.blankDisk("disk"), series.ID), "disc": discTarget(l.disc(0), series.ID, true),
			}[kind]
			first := tapeTarget("FST001", series.ID)
			l.complete(l.archive(400*kib), first)
			l.complete(l.archive(200*kib, 0, 300*kib), target)
			files := 3
			if kind != "disc" {
				l.complete(l.archive(100*kib), appendTo(target))
				files++
			}

			// A Media Scan finds every file, the Media header and the parity shard as recorded.
			spec := &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: target.Kind, Device: target.Device}}
			if target.Kind == entity.MediaKind_MEDIA_KIND_VOLUME {
				spec.SignaturePolicy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
			}
			scanned, err := l.scans.Create(t.Context(), &entity.CreateScanJobRequest{Spec: spec})
			require.NoError(t, err)
			scan := l.wait(scanned.Job.Id)
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, scan.Status, scan.Error)
			found, err := l.scans.GetProgress(t.Context(), &entity.GetScanJobProgressRequest{Id: scanned.Job.Id})
			require.NoError(t, err)
			require.EqualValues(t, files, found.UnchangedCount)
			require.EqualValues(t, 1, found.Series.GetHealthyParityShardCount())
			require.Empty(t, found.Series.GetUnhealthyParityShards())
			require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, found.Series.GetMediaHeader())

			l.restoreAll(target, first)
		})
	}
}

// restoreAll restores the whole Library from these Media, in this order, and compares each output with its
// original.
func (l *seriesLab) restoreAll(sources ...*entity.ArchiveMediaTarget) {
	l.t.Helper()
	t, output := l.t, filepath.Join(l.root, "restored")
	require.NoError(t, os.Mkdir(output, 0o755))
	location, err := l.locations.Create(t.Context(), &entity.CreateLocationRequest{
		Location: &entity.Location{Name: "Restored", RootPath: output, RestoreTarget: true}})
	require.NoError(t, err)
	created, err := l.restores.Create(t.Context(), &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		Destination: &entity.RestoreDestination{LocationId: location.Location.Id},
		Selections:  []*entity.FileSelection{{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: 0}}, Scope: entity.FileScope_FILE_SCOPE_ALL}},
	}})
	require.NoError(t, err)
	l.ready(created.Job.Id)
	for _, source := range sources {
		l.insert(source)
		_, err = l.restores.RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: created.Job.Id,
			Target: &entity.ReadMediaTarget{Kind: source.Kind, Device: source.Device}})
		require.NoError(t, err)
		require.Empty(t, l.wait(created.Job.Id).Error)
	}
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, l.wait(created.Job.Id).Status)

	// Each original has its equal among the outputs.
	originals := l.original()
	require.NoError(t, filepath.WalkDir(originals, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(originals, filename)
		require.NoError(t, err)
		found, err := filepath.Glob(filepath.Join(output, "*", "*", relative))
		require.NoError(t, err)
		require.Len(t, found, 1, relative)
		want, err := os.ReadFile(filename)
		require.NoError(t, err)
		got, err := os.ReadFile(found[0])
		require.NoError(t, err)
		require.True(t, bytes.Equal(want, got), relative)
		return nil
	}))
}

func TestClosedSeriesGivesBackALostMember(t *testing.T) {
	// What Archive Jobs wrote on four kinds of Media rebuilds the files of a lost one. The last data member
	// needs the parity shards on the closing Media.
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("rebuilt", 2, 1, 512*kib)
	first, second := ltfsTarget("SER001", series.ID), volumeSeriesTarget(l.blankDisk("disk"), series.ID)
	lost, closing := tapeTarget("SER003", series.ID), discTarget(l.disc(0), 0, true)
	l.complete(l.archive(90*kib, 200*kib), first)
	l.complete(l.archive(700*kib), second)
	l.complete(l.archive(300*kib, 500*kib, 10), lost)
	l.complete(l.closeJob(series.ID), closing)
	reply, err := l.media.Delete(t.Context(), &entity.DeleteMediaRequest{Ids: []int64{l.members(series.ID)[2].ID}})
	require.NoError(t, err)
	require.EqualValues(t, 1, reply.LostMediaCount)
	l.restoreAll(first, second, closing)
}
