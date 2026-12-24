//go:build linux || darwin

package archive_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

const (
	crashRootVariable = "YATM_TEST_SERIES_CRASH_ROOT"
	crashNameVariable = "YATM_TEST_SERIES_CRASH"
	// crashExit is the exit code of a process that died where its case wants it to.
	crashExit = 3
)

// crashCase is one moment at which the service dies.
type crashCase struct {
	// m is the series' m; many parity shards make a computation long enough to die in.
	m int
	// shardSize is 256 KiB when it is 0.
	shardSize int64
	// jobs are the sizes of the originals of the Archive that the process dies in, nil when it closes the series.
	jobs []int
	// target is what that Job writes.
	target func(l *seriesLab, series int64) *entity.ArchiveMediaTarget
	// die arranges the death in the child process, which calls the function it is given.
	die func(l *seriesLab, series int64, die func())
	// unregistered marks a death that leaves local data shards of a member that was never registered, which
	// the next opening of the series removes.
	unregistered bool
}

var crashCases = map[string]crashCase{
	"in the data area": {m: 2, jobs: []int{100 * kib, 250 * kib}, target: appendToSecond, die: func(l *seriesLab, _ int64, die func()) {
		l.onWrite("SER002", 50, die)
	}},
	"after the filemark of the data": {m: 2, jobs: []int{100 * kib, 250 * kib}, target: appendToSecond, die: func(l *seriesLab, _ int64, die func()) {
		l.afterFilemark(1, die)
	}},
	"in the parity area": {m: 2, jobs: []int{100 * kib}, target: formatThird, die: func(l *seriesLab, _ int64, die func()) {
		// The filemarks before it end the Media header and the first parity shard.
		l.afterFilemark(2, func() { l.onWrite("SER003", 10, die) })
	}},
	"after the parity area": {m: 2, jobs: []int{100 * kib}, target: formatThird, die: func(l *seriesLab, _ int64, die func()) {
		l.afterFilemark(3, die)
	}},
	"in the computation": {m: 60, jobs: []int{100 * kib}, target: formatThird, die: func(l *seriesLab, series int64, die func()) {
		l.watch(die, func() bool {
			progress, _ := l.exe.SeriesComputation(series)
			return progress != nil && progress.Group == 2 && progress.DoneBytes > 0
		})
	}},
	"in the data area of an unregistered Disc": {m: 2, shardSize: 32 << 20, jobs: []int{300 * kib, 40 << 20}, unregistered: true, target: func(l *seriesLab, series int64) *entity.ArchiveMediaTarget {
		return discTarget(l.disc(0), series, false)
	}, die: func(l *seriesLab, series int64, die func()) {
		l.watch(die, func() bool {
			_, err := os.Stat(filepath.Join(l.root, "scratch", "data", fmt.Sprintf("series-%d", series), "data-3-1"))
			return err == nil
		})
	}},
	"in a closing Media": {m: 2, target: closingTape, die: func(l *seriesLab, _ int64, die func()) {
		l.afterFilemark(1, func() { l.onWrite("CLO001", 10, die) })
	}},
	"in the computation of closing": {m: 60, target: closingTape, die: func(l *seriesLab, series int64, die func()) {
		l.watch(die, func() bool {
			progress, _ := l.exe.SeriesComputation(series)
			return progress != nil && progress.Group == 3 && progress.DoneBytes > 0
		})
	}},
	"after a closing Media is registered": {m: 2, target: func(l *seriesLab, _ int64) *entity.ArchiveMediaTarget {
		return volumeSeriesTarget(l.blankDisk("closing"), 0)
	}, die: func(l *seriesLab, series int64, die func()) {
		l.watch(die, func() bool {
			members, err := l.lib.ListSeriesMembers(l.t.Context(), series)
			return err == nil && len(members) == 3
		})
	}},
}

func appendToSecond(*seriesLab, int64) *entity.ArchiveMediaTarget {
	return appendTo(tapeTarget("SER002", 0))
}

func formatThird(_ *seriesLab, series int64) *entity.ArchiveMediaTarget {
	return tapeTarget("SER003", series)
}

func closingTape(*seriesLab, int64) *entity.ArchiveMediaTarget { return tapeTarget("CLO001", 0) }

// afterFilemark runs act once after the filemark of this number from now on.
func (l *seriesLab) afterFilemark(number int, act func()) {
	marks := 0
	l.onCommand = func(_ string, command tape.Command) func(*tape.Response, *error) {
		if !isFilemark(command) {
			return nil
		}
		if marks++; marks != number {
			return nil
		}
		return func(*tape.Response, *error) { act() }
	}
}

// watch runs act as soon as reached reports true.
func (l *seriesLab) watch(act func(), reached func() bool) {
	go func() {
		for !reached() {
			time.Sleep(50 * time.Microsecond)
		}
		act()
	}()
}

func TestSeriesSurvivesAProcessThatDies(t *testing.T) {
	for name, crash := range crashCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Two members precede the write: a sealed one and one that takes data.
			root := realDir(t, t.TempDir())
			l := openSeriesLab(t, root)
			series := l.series("crash", 2, crash.m, max(crash.shardSize, 256*kib))
			l.complete(l.archive(300*kib), tapeTarget("SER001", series.ID))
			l.complete(l.archive(100*kib), tapeTarget("SER002", series.ID))
			var id int64
			if crash.jobs != nil {
				id = l.archive(crash.jobs...)
			} else {
				id = l.closeJob(series.ID)
			}
			l.settle()
			l.save()

			// Another process runs the Job and dies in it.
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSeriesDyingProcess$", "-test.v")
			child.Env = append(os.Environ(), crashRootVariable+"="+root, crashNameVariable+"="+name)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit) && exit.ExitCode() == crashExit, "the process did not die in time, err=%v\n%s", err, output)

			// The restarted service finds Library, local shards and Media in agreement, and computes again what
			// was not finished.
			l = openSeriesLab(t, root)
			if !crash.unregistered {
				l.verify(series.ID)
			}
			if crash.jobs != nil {
				require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.wait(id).Status)
				if job := l.write(id, crash.target(l, series.ID)); job.Status != entity.JobStatus_JOB_STATUS_COMPLETED {
					// A cartridge that ends in the middle of a Tape file, or a member that is full, takes no more.
					l.complete(id, tapeTarget("SER004", series.ID))
				}
				l.verify(series.ID)
				id = l.closeJob(series.ID)
			}

			// The series goes on to its end as if nothing had happened: all parity equals that of its data. With
			// many parity shards a few closing Media show it.
			for number := 1; l.wait(id).Status != entity.JobStatus_JOB_STATUS_COMPLETED; number++ {
				require.LessOrEqual(t, number, crash.m)
				job := l.write(id, tapeTarget(fmt.Sprintf("END%03d", number), 0))
				require.Empty(t, job.Error)
				if number == 3 {
					l.verify(series.ID)
					return
				}
			}
			last := library.LastDataMember(l.members(series.ID))
			require.Equal(t, int(*last.SeriesNumber)+1, l.verify(series.ID), "every group with data is on Media")
			l.requireClosed(series.ID)
		})
	}
}

// TestSeriesDyingProcess is the process that dies in a case of TestSeriesSurvivesAProcessThatDies.
func TestSeriesDyingProcess(t *testing.T) {
	root, name := os.Getenv(crashRootVariable), os.Getenv(crashNameVariable)
	if root == "" {
		t.Skip("runs only as a child of TestSeriesSurvivesAProcessThatDies")
	}
	l, crash := openSeriesLab(t, root), crashCases[name]
	series, err := l.lib.ListOpenSeries(t.Context())
	require.NoError(t, err)
	jobs, err := l.jobs.List(t.Context(), &entity.ListJobsRequest{})
	require.NoError(t, err)
	crash.die(l, series[0].ID, func() {
		l.save()
		os.Exit(crashExit)
	})
	var id int64
	for _, job := range jobs.Jobs {
		id = max(id, job.Id)
	}
	job := l.write(id, crash.target(l, series[0].ID))
	t.Logf("the Job ended as %s, error=%q", job.Status, job.Error)
}

func TestSeriesStaysConsistentThroughRandomWrites(t *testing.T) {
	for _, code := range [][2]int{{1, 1}, {2, 1}, {2, 2}, {3, 2}, {1, 3}, {4, 2}} {
		k, m := code[0], code[1]
		t.Run(fmt.Sprintf("%d+%d", k, m), func(t *testing.T) {
			t.Parallel()
			seed := uint64(k*100 + m)
			if value, err := strconv.ParseUint(os.Getenv("YATM_TEST_SERIES_SEED"), 10, 64); err == nil {
				seed = value
			}
			t.Logf("seed %d", seed)
			rng := rand.New(rand.NewPCG(seed, seed))
			l := openSeriesLab(t, realDir(t, t.TempDir()))
			const shardSize = 96 * kib
			series := l.series("random", k, m, shardSize)
			area := k * shardSize
			media, discs, job := 0, 0, int64(0)
			var last *entity.ArchiveMediaTarget

			for len(l.members(series.ID)) < 3*k+m {
				// Take the pending files of the last write along, or new ones that a member can hold.
				if job == 0 {
					sizes := make([]int, 1+rng.IntN(4))
					for index := range sizes {
						sizes[index] = rng.IntN(area * 4 / 5)
					}
					job = l.archive(sizes...)
				}

				// Continue the last member or start the next one, on any kind of Media.
				target := last
				if last == nil || rng.IntN(3) > 0 {
					media++
					switch kind := rng.IntN(5); {
					case kind == 0 && discs < labDiscs:
						target = discTarget(l.disc(discs), series.ID, rng.IntN(2) == 0)
						discs++
					case kind == 1:
						target = volumeSeriesTarget(l.blankDisk(fmt.Sprintf("disk%d", media)), series.ID)
					case kind == 2:
						target = ltfsTarget(fmt.Sprintf("L%05d", media), series.ID)
					default:
						target = tapeTarget(fmt.Sprintf("T%05d", media), series.ID)
					}
				}

				// Let some writes be canceled, meet a failing drive or the end of the Tape.
				l.onCommand = nil
				switch at := 1 + rng.IntN(area/labRecord); rng.IntN(6) {
				case 0:
					l.onWrite(target.Identity, at, func() { _ = l.exe.Cancel(job) })
				case 1:
					l.warnAfter(target.Identity, at)
				case 2:
					l.failWrite(target.Identity, at)
				case 3:
					l.afterFilemark(1+rng.IntN(m+2), func() { _ = l.exe.Cancel(job) })
				}
				members := len(l.members(series.ID))
				if l.write(job, target).Status == entity.JobStatus_JOB_STATUS_COMPLETED {
					job = 0
				}
				l.onCommand = nil
				if len(l.members(series.ID)) > members {
					last = appendTo(target)
					if target.Kind == entity.MediaKind_MEDIA_KIND_DISC {
						last = nil
					}
				}
				if rng.IntN(4) == 0 {
					l = l.reopen()
				}
				if rng.IntN(3) == 0 {
					l.verify(series.ID)
				}
			}

			// Then the series closes, and every parity group with data verifies from Media alone.
			members := l.members(series.ID)
			l.verify(series.ID)
			id := l.closeJob(series.ID)
			for number := 1; number <= m; number++ {
				job := l.write(id, tapeTarget(fmt.Sprintf("CLO%03d", number), 0))
				require.Empty(t, job.Error)
			}
			l.requireClosed(series.ID)
			require.Equal(t, len(members)+k-1, l.verify(series.ID))
		})
	}
}

// failWrite makes the WRITE of this number to the cartridge fail with a hardware error from now on.
func (l *seriesLab) failWrite(barcode string, number int) {
	writes := 0
	l.onCommand = func(loaded string, command tape.Command) func(*tape.Response, *error) {
		if loaded != barcode || !isWrite(command) {
			return nil
		}
		if writes++; writes != number {
			return nil
		}
		return func(response *tape.Response, _ *error) {
			response.Status, response.Sense = 2, tapetest.Sense(4, 0, 0, int32(len(command.Data)))
		}
	}
}
