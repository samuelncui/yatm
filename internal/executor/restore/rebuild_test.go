//go:build linux || darwin

package restore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	healthy = entity.PositionHealth_POSITION_HEALTH_HEALTHY
	damaged = entity.PositionHealth_POSITION_HEALTH_DAMAGED
	missing = entity.PositionHealth_POSITION_HEALTH_MISSING
)

// full returns files that fill a member's data area but for a few bytes, with one in the middle of each
// shard and one across each shard boundary.
func (f *seriesFixture) full() []file {
	size := int(f.params.ShardSize)
	lengths := []int{size * 3 / 4}
	for range f.params.K - 1 {
		lengths = append(lengths, size/2-4096, size/2-4096)
	}
	return f.files(lengths...)
}

// written returns a series of full members on Volumes whose parity shards are all on Media.
func written(t *testing.T, k, m, members int, shardSize int64) *seriesFixture {
	f := newSeriesFixture(t, k, m, shardSize)
	for range members {
		f.member(onVolume, f.full()...)
	}
	f.close(onVolume)
	return f
}

func TestRestoreReadsTheRawCopyOfTheTailWithoutMedia(t *testing.T) {
	// Neither member's group is complete, so both data shards of each are still in scratch.
	f := newSeriesFixture(t, 2, 2, 256<<10)
	f.member(onVolume, f.files(100_000, 300_000, 0)...)
	f.lose(1)
	r := f.restore(false, f.paths(1)...)
	job := r.settled()
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
	require.Empty(t, r.media(false))
	r.check(r.paths...)
	items := r.items()
	require.Len(t, items, 3)
	for _, item := range items {
		require.Equal(t, entity.RestoreSource_RESTORE_SOURCE_SCRATCH, item.Source)
		require.Equal(t, entity.CopyStatus_COPY_STATUS_COMPLETED, item.Status)
		require.Zero(t, item.Candidate.MediaId)
	}
	require.EqualValues(t, 3, r.summary().VerifiedFiles)

	// The copies keep their recorded health.
	for _, path := range r.paths {
		require.Equal(t, missing, f.position(path).HealthStatus)
	}
}

func TestRestoreRebuildsAFileFromKLoads(t *testing.T) {
	f := written(t, 3, 2, 5, 128<<10)
	path := f.paths(3)[0]
	f.mark(damaged, path)
	r := f.restore(false, path)
	require.Len(t, r.needs(), 3)
	for _, media := range r.media(false) {
		require.EqualValues(t, 1, media.FileCount)
		require.EqualValues(t, 1, media.RebuildFileCount)
	}
	for _, item := range r.items() {
		require.Equal(t, entity.RestoreSource_RESTORE_SOURCE_SERIES, item.Source)
	}

	// Each load adds its part and leaves one intermediate result.
	for loads := 1; loads < 3; loads++ {
		require.Empty(t, r.load(r.needs()[0]).Error)
		require.Len(t, r.needs(), 3-loads)
		require.Len(t, r.results(), 1)
		require.EqualValues(t, 1, r.summary().PendingFiles)
	}
	r.finish()
	require.Len(t, r.loads, 3)
	r.check(path)
	require.Equal(t, damaged, f.position(path).HealthStatus)
	require.EqualValues(t, 1, r.summary().VerifiedFiles)
}

func TestRestoreSurvivesTheLossOfAnyMMembers(t *testing.T) {
	for _, code := range []struct{ k, m, members int }{{1, 2, 3}, {2, 1, 4}, {2, 2, 4}, {3, 2, 5}} {
		t.Run(fmt.Sprintf("%d+%d", code.k, code.m), func(t *testing.T) {
			if testing.Short() && code.k > 2 {
				t.Skip("a longer series")
			}
			// Every set of members inside one window of k + m, closing Media and cold start groups included.
			f := written(t, code.k, code.m, code.members, 32<<10)
			window := code.k + code.m
			for lost := uint(1); lost < 1<<len(f.members); lost++ {
				first, count := bits.TrailingZeros(lost), bits.OnesCount(lost)
				if bits.Len(lost)-first > window || count < code.m || count > code.m+1 {
					continue
				}
				var numbers, data []int
				for number := 1; number <= len(f.members); number++ {
					if lost>>(number-1)&1 != 0 {
						numbers = append(numbers, number)
						if number <= code.members {
							data = append(data, number)
						}
					}
				}
				if len(data) == 0 {
					continue
				}
				f.lose(numbers...)
				r := f.restore(false, f.paths(data...)...)
				if count == code.m {
					r.finish()
					r.check(r.paths...)
					f.heal()
					continue
				}

				// One more than m of the members that hold one group leave some file without a solution. The
				// groups at the end have their parity shards on closing Media instead of the next members.
				job := r.settled()
				if first+window <= code.members {
					require.Equal(t, entity.JobStatus_JOB_STATUS_FAILED, job.Status, "lost %v", numbers)
				}
				if job.Status == entity.JobStatus_JOB_STATUS_FAILED {
					require.Contains(t, job.Error, "has no archived copy that can be restored, the usable shards of parity group")
				} else {
					r.finish()
					r.check(r.paths...)
				}
				f.heal()
			}
		})
	}
}

func TestRestoreRebuildsFromLocalParityShards(t *testing.T) {
	for _, test := range []struct{ k, loads int }{{2, 0}, {3, 1}} {
		t.Run(fmt.Sprintf("%d+2", test.k), func(t *testing.T) {
			// Sealing the last member completes its group, whose parity shards no Media holds yet. Only the
			// member's first data shard is in it.
			f := newSeriesFixture(t, test.k, 2, 64<<10)
			for range test.k {
				f.member(onVolume, f.full()...)
			}
			require.NoError(t, f.hold.Seal(context.Background()))
			f.members[test.k-1].media, _ = f.lib.GetMedia(context.Background(), f.members[test.k-1].media.ID)
			f.idle()
			f.lose(test.k)
			path := f.paths(test.k)[0]
			require.NoFileExists(t, filepath.Join(f.dataScratch, fmt.Sprintf("series-%d", f.series.ID), fmt.Sprintf("data-%d-1", test.k)))
			r := f.restore(false, path)
			require.Len(t, r.needs(), test.loads)
			r.finish()
			require.Len(t, r.loads, test.loads)
			r.check(path)
			require.Equal(t, entity.RestoreSource_RESTORE_SOURCE_SERIES, r.items()[path].Source)
		})
	}
}

func TestRestoreRebuildsAcrossShardsObjectsAndVoidedFiles(t *testing.T) {
	const size = 64 << 10
	f := newSeriesFixture(t, 2, 2, size)
	for number := 1; number <= 4; number++ {
		// Two objects with a voided file, whose zeros and Raw frames belong to no copy, in each member at
		// other places, so that every rebuilt range meets the end of an object and a voided file on some
		// member.
		first := f.files(size/2+number*1000, 9000, size/2-number*2000)
		first[1].void = true
		f.member(onVolume, first...)
		second := []file{{path: fmt.Sprintf("%02d/x", number), data: f.random(size / 3)}, {path: fmt.Sprintf("%02d/y", number), data: f.random(10)}}
		f.append(second...)
	}
	f.close(onVolume)
	require.Len(t, f.members[2].media.Profile.Series.DataObjects, 2)

	// The voided file is no copy, and some file lies in two data shards.
	paths := f.paths(3)
	require.Len(t, paths, 4)
	f.lose(3)
	r := f.restore(false, paths...)
	var files []File
	require.NoError(t, r.runner.db.Find(&files).Error)
	pieces := 0
	for _, file := range files {
		pieces = max(pieces, len(file.Rebuild.Pieces))
	}
	require.Equal(t, 2, pieces)
	r.finish()
	r.check(paths...)
}

func TestRestorePlansAgainWhenACopyFails(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	paths := f.paths(2)
	f.damage(paths[1])
	r := f.restore(false, paths...)
	require.Equal(t, []int{2}, r.needs())

	// The failed copy is recorded and replaced by the Media its rebuild needs; the other files are restored.
	job := r.load(2)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.NotEmpty(t, job.Error)
	require.NotEqual(t, healthy, f.position(paths[1]).HealthStatus)
	needs := r.needs()
	require.Len(t, needs, 2)
	require.NotContains(t, needs, 2)
	require.EqualValues(t, len(paths)-1, r.summary().VerifiedFiles)
	r.finish()
	r.check(paths...)
	require.EqualValues(t, len(paths), r.summary().VerifiedFiles)
}

func TestRestoreUsesOnlyHealthySources(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.lose(3)

	// The file lies in the member's first data shard, whose group has its other data shard on member 2 and
	// its parity shards on members 4 and 5.
	group := int64(3)
	shards, err := f.lib.ListParityShards(t.Context(), library.ParityShardFilter{SeriesID: f.series.ID, Group: &group})
	require.NoError(t, err)
	require.Len(t, shards, 2)
	for _, test := range []struct {
		name string
		mark func()
		want []int
	}{
		{"a copy in the range", func() { f.mark(missing, f.paths(2)...) }, []int{4, 5}},
		{"a copy elsewhere", func() { f.mark(damaged, f.paths(2)[0]); f.lose(5) }, []int{2, 4}},
		{"a parity shard", func() {
			require.NoError(t, f.lib.SetParityShardHealth(t.Context(), shards[0].ID, damaged, 1, 0))
		}, []int{2, 5}},
		{"a lost Media", func() { f.lose(5) }, []int{2, 4}},
		{"too few left", func() {
			require.NoError(t, f.lib.SetParityShardHealth(t.Context(), shards[0].ID, damaged, 1, 0))
			f.lose(5)
		}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.heal()
			f.lose(3)
			test.mark()
			r := f.restore(false, path)
			if test.want == nil {
				require.Contains(t, r.settled().Error, "has no archived copy that can be restored")
				return
			}
			require.Equal(t, test.want, r.needs())
			r.finish()
			r.check(path)
		})
	}
}

func TestRestoreReplacesASourceThatFails(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.lose(3)
	shards, err := f.lib.ListParityShards(t.Context(), library.ParityShardFilter{MediaID: f.members[3].media.ID})
	require.NoError(t, err)
	r := f.restore(false, path)
	require.Equal(t, []int{4, 5}, r.needs())

	// Member 5 is held when the parity shard on member 4 turns out damaged, which member 2 replaces.
	require.Empty(t, r.load(5).Error)
	require.Len(t, r.results(), 1)
	for _, shard := range shards {
		f.flip(f.members[3], shard.Place, 20_000)
	}
	job := r.load(4)
	require.Contains(t, job.Error, "for a rebuild failed")
	shards, err = f.lib.ListParityShards(t.Context(), library.ParityShardFilter{MediaID: f.members[3].media.ID})
	require.NoError(t, err)
	require.Contains(t, []entity.PositionHealth{shards[0].HealthStatus, shards[1].HealthStatus}, entity.PositionHealth_POSITION_HEALTH_UNREADABLE)
	require.Equal(t, []int{2, 5}, r.needs())
	r.finish()
	r.check(path)

	// With another source gone too, the file ends and the Job with it.
	f.heal()
	f.lose(2, 3)
	r = f.restore(false, path)
	require.Equal(t, []int{4, 5}, r.needs())
	job = r.load(4)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status)
	require.Contains(t, job.Error, "1 files cannot be restored")
	require.EqualValues(t, 1, r.summary().FailedFiles)
	require.Zero(t, r.summary().VerifiedFiles+r.summary().UnlinkedFiles+r.summary().PendingFiles)
	item := r.items()[path]
	require.True(t, item.Failed)
	require.Contains(t, item.ResultMessage, "Not restored: no usable copy")
	require.Empty(t, r.results())
}

func TestRestoreKeepsALossMarkedWhileItReads(t *testing.T) {
	// The user deletes a member while a Job reads its copies; the reads succeed.
	f := written(t, 2, 2, 3, 64<<10)
	paths := f.paths(2)
	r := f.restore(false, paths...)
	marked := false
	require.NoError(t, r.runner.db.Callback().Update().Before("gorm:update").Register("test:lose", func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]any); ok && values["health_pending"] == true && !marked {
			marked = true
			f.lose(2)
		}
	}))
	job := r.load(2)
	require.NoError(t, r.runner.db.Callback().Update().Remove("test:lose"))
	require.True(t, marked)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
	r.check(paths...)
	for _, path := range paths {
		require.Equal(t, missing, f.position(path).HealthStatus, path)
	}
}

func TestRestoreReplacesTheCopiesOfAMemberLostSince(t *testing.T) {
	// again plans without a Media, which is all a Job whose only Media is lost can do.
	again := func(t *testing.T, r *seriesRestore) *executor.Job {
		t.Helper()
		_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true})
		require.NoError(t, err)
		return r.settled()
	}

	t.Run("by a rebuild", func(t *testing.T) {
		f := written(t, 2, 2, 5, 64<<10)
		r := f.restore(false, f.paths(3)...)
		require.Equal(t, []int{3}, r.needs())
		f.lose(3)
		require.Empty(t, again(t, r).Error)
		require.NotEmpty(t, r.needs())
		require.NotContains(t, r.needs(), 3)
		r.finish()
		r.check(r.paths...)
	})

	t.Run("by the scratch directory", func(t *testing.T) {
		f := newSeriesFixture(t, 2, 2, 256<<10)
		f.member(onVolume, f.files(100_000, 300_000)...)
		r := f.restore(false, f.paths(1)...)
		require.Equal(t, []int{1}, r.needs())
		f.lose(1)
		job := again(t, r)
		require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
		require.Empty(t, r.media(false))
		r.check(r.paths...)
	})

	t.Run("by nothing", func(t *testing.T) {
		// The other member goes on, and the file of the lost one ends with the reason.
		f := written(t, 2, 2, 5, 64<<10)
		paths := []string{f.paths(1)[0], f.paths(3)[0]}
		r := f.restore(false, paths...)
		require.Equal(t, []int{1, 3}, r.needs())
		f.lose(3, 4, 5)
		require.Contains(t, r.load(1).Error, "1 files cannot be restored")
		require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, r.settled().Status)
		require.True(t, r.items()[paths[1]].Failed)
		require.EqualValues(t, 1, r.summary().VerifiedFiles)
		require.EqualValues(t, 1, r.summary().FailedFiles)
		r.check(paths[0])
	})

	t.Run("by another copy", func(t *testing.T) {
		// The copy outside the series is healthy, or damaged and allowed once no rebuild is left.
		for _, health := range []entity.PositionHealth{healthy, damaged} {
			f := written(t, 2, 2, 5, 64<<10)
			path := f.paths(3)[0]
			_, identity, _ := f.volumes.Add(t, "plain", false)
			createMediaFile(t, f.lib, &library.Media{Kind: onVolume, Identity: identity, Name: "plain", Profile: entity.NewVolumeProfile("SN-plain", false)}, "", "plain.bin", f.content[path], nil)
			plain, err := f.lib.GetMediaByIdentity(t.Context(), onVolume, identity)
			require.NoError(t, err)
			copies, err := f.lib.ListMediaFilePositions(t.Context(), plain.ID, "", 1)
			require.NoError(t, err)
			require.NoError(t, f.lib.PublishPositionHealth(t.Context(), &library.PositionHealthObservation{PositionID: copies[0].ID, Health: health, CheckedAtNS: 1}))
			if health == damaged {
				f.lose(4, 5)
			}
			r := f.restore(true, path)
			f.lose(3)
			require.Empty(t, again(t, r).Error)
			listed := r.media(false)
			require.Len(t, listed, 1)
			require.Equal(t, plain.ID, listed[0].MediaId)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, listed[0].Status)
		}
	})

	t.Run("not when a check found them since", func(t *testing.T) {
		// A Media Scan reads the files of a lost member whose Media header is damaged, and leaves it lost.
		f := written(t, 2, 2, 5, 64<<10)
		path := f.paths(3)[0]
		r := f.restore(false, path)
		f.lose(3)
		f.mark(healthy, path)
		require.Empty(t, again(t, r).Error)
		require.Equal(t, []int{3}, r.needs())
		r.finish()
		r.check(path)
	})
}

func TestRestoreEndsTheFilesOfADeletedSeries(t *testing.T) {
	for _, test := range []struct {
		name string
		row  bool // delete the series' record too
		held int  // the loads before the deletion, of two
	}{{"its members", false, 0}, {"its members after a load", false, 1}, {"its record too", true, 1}, {"after every load", true, 2}} {
		t.Run(test.name, func(t *testing.T) {
			f := written(t, 2, 2, 5, 64<<10)
			path := f.paths(3)[0]
			output := filepath.Join("Unforged", f.members[2].media.Identity, path)
			f.lose(3)
			r := f.restore(false, path)
			needs := r.needs()
			require.Len(t, needs, 2)
			if test.held > 0 {
				require.Empty(t, r.load(needs[0]).Error)
			}
			if test.held == 2 {
				// The operator cancels once the last source is recorded, so the file itself is not restored yet.
				require.NoError(t, r.runner.db.Callback().Update().Before("gorm:update").Register("test:cancel", func(tx *gorm.DB) {
					if values, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "copies" && values["held"] == true {
						_ = f.exe.Cancel(r.id)
					}
				}))
				require.Equal(t, "Cancelled by the operator", r.load(needs[1]).Error)
				require.NoError(t, r.runner.db.Callback().Update().Remove("test:cancel"))
			}

			// Deleting every member leaves the Job without the records of the shards it planned with.
			f.deleteMembers(1, 2, 3, 4, 5, 6, 7)
			if test.row {
				require.NoError(t, f.lib.DeleteSeries(t.Context(), f.series.ID, nil))
			}
			_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true})
			require.NoError(t, err)
			job := r.settled()
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
			require.Empty(t, r.results())

			// An intermediate result that holds every source needs none of the records any more.
			if test.held == 2 {
				require.Empty(t, job.Error)
				content, err := os.ReadFile(filepath.Join(r.output, output))
				require.NoError(t, err)
				require.Equal(t, f.content[path], content)
				return
			}
			require.Contains(t, job.Error, "1 files cannot be restored")
			require.EqualValues(t, 1, r.summary().FailedFiles)
			item := r.items()[path]
			require.True(t, item.Failed)
			require.Contains(t, item.ResultMessage, "Not restored: no usable copy")
		})
	}
}

func TestRestorePlansWithoutADeletedMember(t *testing.T) {
	// The Job holds what member 2 gave and still needs member 5 when an interrupted deletion of the series
	// has removed member 2 only.
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.lose(3)
	shards, err := f.lib.ListParityShards(t.Context(), library.ParityShardFilter{MediaID: f.members[3].media.ID})
	require.NoError(t, err)
	for _, shard := range shards {
		require.NoError(t, f.lib.SetParityShardHealth(t.Context(), shard.ID, damaged, 1, 0))
	}
	r := f.restore(false, path)
	require.Equal(t, []int{2, 5}, r.needs())
	require.Empty(t, r.load(2).Error)
	require.NoError(t, f.db.Delete(&library.Media{}, f.members[1].media.ID).Error)

	// The manifest keeps what is left to load, whenever the plan is recorded again.
	var file File
	require.NoError(t, r.runner.db.First(&file).Error)
	planner := r.runner.newRebuildPlanner()
	kept, found, _, err := planner.plan(t.Context(), &file)
	require.NoError(t, err)
	require.Nil(t, found)
	require.NoError(t, planner.save(t.Context(), r.runner.db, []savedRebuild{{itemID: file.ItemID, rebuild: kept}}))
	require.Equal(t, []int{5}, r.needs())

	// A read that meets a deleted member fails alone.
	_, err = r.runner.newSourceReader(nil).openData(t.Context(), shardKey{series: f.series.ID, group: 3, number: 2, index: 2}, 0, 1)
	require.ErrorContains(t, err, "member 2 of Media series 1 is not recorded")
	r.finish()
	r.check(path)
}

func TestRestoreRecordsTheCopiesInAnUnreadableSource(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.lose(3)
	shards, err := f.lib.ListParityShards(t.Context(), library.ParityShardFilter{MediaID: f.members[3].media.ID})
	require.NoError(t, err)
	for _, shard := range shards {
		require.NoError(t, f.lib.SetParityShardHealth(t.Context(), shard.ID, damaged, 1, 0))
	}
	r := f.restore(false, path)
	require.Equal(t, []int{2, 5}, r.needs())
	for _, shard := range shards {
		require.NoError(t, f.lib.SetParityShardHealth(t.Context(), shard.ID, healthy, 2, 0))
	}

	// The data object is gone, so the copies the read would have met are missing.
	object := filepath.Join(f.volumes.Scripts.Root, filepath.Base(f.members[1].device), "data", f.members[1].media.Profile.Series.DataObjects[0].Place.GetPath())
	require.NoError(t, os.Remove(object))
	require.Contains(t, r.load(2).Error, "data shard 2 of member 2 for a rebuild failed")
	health := make(map[entity.PositionHealth]int)
	for _, position := range f.positions(f.members[1]) {
		health[position.HealthStatus]++
	}
	require.NotZero(t, health[missing])
	require.NotZero(t, health[healthy], "only the copies in the read range are known to be missing")
	require.Equal(t, []int{4, 5}, r.needs())
	r.finish()
	r.check(path)
}

func TestRestoreRefusesARebuildWithoutSpace(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.lose(3)
	r := f.restore(false, path)
	needs := r.needs()
	stored := *f.position(path).StoredSize
	f.exe.UseFreeBytes(func(directory string) (int64, error) {
		require.Equal(t, f.parityScratch, directory)
		return stored - 1, nil
	})
	job := r.load(needs[0])
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Contains(t, job.Error, fmt.Sprintf("needed=%d free=%d bytes", stored, stored-1))
	require.Equal(t, needs, r.needs())
	require.Empty(t, r.results())
	f.exe.UseFreeBytes(func(string) (int64, error) { return stored, nil })
	r.finish()
	r.check(path)
}

func TestRestoreFailsAFileWhoseRebuildDiffers(t *testing.T) {
	// Raw bytes of a data area carry no checksum, so damage nobody recorded shows in the rebuilt file only.
	f := written(t, 2, 2, 5, 64<<10)
	paths := f.paths(3)
	f.lose(3, 5)
	r := f.restore(false, paths...)
	require.Contains(t, r.needs(), 2)
	f.flip(f.members[1], f.members[1].media.Profile.Series.DataObjects[0].Place, 64<<10+1000)
	var failures []string
	for len(r.needs()) > 0 {
		if job := r.load(r.needs()[0]); job.Error != "" {
			failures = append(failures, job.Error)
		}
	}
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, r.settled().Status)
	require.Len(t, failures, 1)
	require.Contains(t, failures[0], errRebuildDiffers.Error())
	require.EqualValues(t, 1, r.summary().FailedFiles)
	require.EqualValues(t, len(paths)-1, r.summary().VerifiedFiles)
	require.True(t, r.items()[paths[0]].Failed)
	_, err := r.restored(paths[0])
	require.ErrorIs(t, err, os.ErrNotExist)
	r.check(paths[1:]...)
}

func TestRestoreReadsDamagedCopiesLast(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.mark(damaged, path)

	// A rebuild comes first, whatever the Job allows.
	r := f.restore(true, path)
	require.NotContains(t, r.needs(), 3)
	r.finish()
	r.check(path)

	// Without a solution the damaged copy is what is left, but only when it is allowed.
	f.lose(4, 5)
	require.Contains(t, f.restore(false, path).settled().Error, "has no archived copy that can be restored")
	r = f.restore(true, path)
	require.Equal(t, []int{3}, r.needs())
	require.Zero(t, r.media(true)[0].RebuildFileCount)
	require.Equal(t, entity.RestoreSource_RESTORE_SOURCE_COPY, r.items()[path].Source)
	r.finish()
	r.check(path)

	// It also comes after a rebuild that failed.
	f.heal()
	f.mark(damaged, path)
	f.lose(5)
	r = f.restore(true, path)
	require.Equal(t, []int{2, 4}, r.needs())
	f.flip(f.members[1], f.members[1].media.Profile.Series.DataObjects[0].Place, 64<<10+1000)
	require.Empty(t, r.load(2).Error)
	require.Contains(t, r.load(4).Error, errRebuildDiffers.Error())
	require.Equal(t, []int{3}, r.needs())
	require.Zero(t, r.summary().FailedFiles)
}

func TestRestoreKeepsADamagedOutputOnlyWithoutARebuild(t *testing.T) {
	// The content has a copy outside the series too, whose bytes changed since it was recorded.
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	f.mark(damaged, path)
	device, identity, directory := f.volumes.Add(t, "plain", false)
	content := slices.Clone(f.content[path])
	createMediaFile(t, f.lib, &library.Media{Kind: onVolume, Identity: identity, Name: "plain", Profile: entity.NewVolumeProfile("SN-plain", false)}, "", "plain.bin", content, nil)
	content[100] ^= 1
	require.NoError(t, os.WriteFile(filepath.Join(directory, "plain.bin"), content, 0o600))
	load := func(r *seriesRestore) *executor.Job {
		t.Helper()
		_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, Target: &entity.ReadMediaTarget{Kind: onVolume, Device: device}})
		require.NoError(t, err)
		return r.settled()
	}
	plain, err := f.lib.GetMediaByIdentity(t.Context(), onVolume, identity)
	require.NoError(t, err)
	heal := func() {
		position, err := f.lib.ListMediaFilePositions(t.Context(), plain.ID, "", 1)
		require.NoError(t, err)
		require.Equal(t, damaged, position[0].HealthStatus)
		require.NoError(t, f.lib.PublishPositionHealth(t.Context(), &library.PositionHealthObservation{PositionID: position[0].ID, Health: healthy, CheckedAtNS: 1}))
	}

	// Its damaged output is refused while the series gives the file.
	r := f.restore(true, path)
	require.Contains(t, load(r).Error, "checksum mismatch")
	require.Equal(t, []int{4, 5}, r.needs())
	r.finish()
	r.check(path)
	heal()

	// Without that it is what the Job allows.
	f.lose(4, 5)
	r = f.restore(true, path)
	job := load(r)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status)
	require.Empty(t, job.Error)
	require.EqualValues(t, 1, r.summary().DamagedFiles)
}

func TestChooseMediaForAFailedMember(t *testing.T) {
	for _, code := range []struct{ k, m int }{{4, 2}, {6, 2}, {8, 3}} {
		t.Run(fmt.Sprintf("%d+%d", code.k, code.m), func(t *testing.T) {
			// A member in the middle of a long series: each of its data shards is in another group.
			params := parity.Params{K: code.k, M: code.m, ShardSize: 1}
			coder, err := parity.NewCoder(code.k, code.m)
			require.NoError(t, err)
			failed := 2 * code.k
			var systems []*pieceSystem
			for index := 1; index <= code.k; index++ {
				group, _ := params.DataGroup(parity.DataShard{Member: failed, Index: index})
				systems = append(systems, codeSystem(params, coder, group, failed))
			}
			chosen := chooseMedia(systems, nil)
			require.Len(t, chosen, 2*code.k-code.m)
			for _, system := range systems {
				_, ok := system.solve(rankMedia(chosen, nil))
				require.True(t, ok)
			}
			require.Equal(t, fewestLoads(systems, code.k), len(chosen))

			// Media the Job loads anyway cost nothing and are used first.
			loaded := map[int64]bool{int64(failed - code.k + 1): true, int64(failed + 1): true}
			others := chooseMedia(systems, loaded)
			require.Less(t, len(others), len(chosen))
			for mediaID := range loaded {
				require.False(t, others[mediaID])
			}
			for _, system := range systems {
				_, ok := system.solve(rankMedia(others, loaded))
				require.True(t, ok)
			}
		})
	}
}

// codeSystem returns what gives the failed member's data shard of a group when every other member is
// there; each Media has its series number as its ID.
func codeSystem(params parity.Params, coder *parity.Coder, group, failed int) *pieceSystem {
	system := &pieceSystem{target: shardKey{series: 1, group: int64(group), number: int64(failed), index: uint32(group - failed + 1)}}
	columns := []int{failed}
	for _, shard := range params.GroupData(group) {
		if shard.Member != failed {
			columns = append(columns, shard.Member)
			equation := make([]byte, params.K)
			equation[len(columns)-1] = 1
			system.shards = append(system.shards, usableShard{equation: equation,
				shardPlace: shardPlace{mediaID: int64(shard.Member), shard: shardKey{series: 1, group: int64(group), number: int64(shard.Member), index: uint32(shard.Index)}}})
		}
	}
	for r := 1; r <= params.M; r++ {
		equation := make([]byte, params.K)
		for position, shard := range params.GroupData(group) {
			equation[slices.Index(columns, shard.Member)] = coder.Coefficient(r, position+1)
		}
		system.shards = append(system.shards, usableShard{equation: equation,
			shardPlace: shardPlace{mediaID: int64(group + r), shard: shardKey{series: 1, group: int64(group), index: uint32(r)}}})
	}
	return system
}

// fewestLoads tries every set of Media, of which any k with a shard of a group give the group.
func fewestLoads(systems []*pieceSystem, k int) int {
	var media []int64
	groups := make([]uint, len(systems))
	for i, system := range systems {
		for _, shard := range system.shards {
			index := slices.Index(media, shard.mediaID)
			if index < 0 {
				index, media = len(media), append(media, shard.mediaID)
			}
			groups[i] |= 1 << index
		}
	}
	fewest := len(media)
	for set := uint(0); set < 1<<len(media); set++ {
		if n := bits.OnesCount(set); n < fewest && !slices.ContainsFunc(groups, func(group uint) bool { return bits.OnesCount(set&group) < k }) {
			fewest = n
		}
	}
	return fewest
}

func TestRestoreRebuildsAWholeMember(t *testing.T) {
	const k, m = 4, 2
	f := written(t, k, m, 8, 32<<10)
	f.lose(5)
	r := f.restore(false, f.paths(5)...)
	require.Len(t, r.needs(), 2*k-m)
	r.finish()
	require.Len(t, r.loads, 2*k-m)
	r.check(r.paths...)
}

func TestRestorePlansManyFilesInLittleMemory(t *testing.T) {
	// A lost member holds many small files, which lie in the same few data shards.
	const count = 5000
	f := written(t, 4, 2, 8, 64<<10)
	f.lose(5)
	r := f.restore(false, f.paths(5)[0])
	member, err := f.lib.GetMedia(t.Context(), f.members[4].media.ID)
	require.NoError(t, err)
	object := member.Profile.Series.DataObjects[0]
	size := object.LengthBytes / count
	positions, files := make([]*library.Position, count), make([]*File, count)
	for i := range positions {
		name, sum := fmt.Sprintf("small-%04d", i), sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		signature, err := entity.NewFileSignature(sum[:], size)
		require.NoError(t, err)
		positions[i] = &library.Position{MediaID: member.ID, Path: name, Name: name, Signature: signature, Size: size, StoredSize: &size, HealthStatus: missing,
			StorageMetadata: &entity.StorageMetadata{Backend: &entity.StorageMetadata_Tar{Tar: &entity.TarMetadata{ObjectPath: object.Place.GetPath(), OffsetBytes: uint64(int64(i) * size)}}}}
		files[i] = &File{ItemID: int64(1_000_000 + i), Path: name, Size: size, Selected: &entity.RestoreSelected{Signature: signature}}
	}
	require.NoError(t, f.db.CreateInBatches(positions, 500).Error)
	require.NoError(t, r.runner.db.CreateInBatches(files, 500).Error)

	// Measure what planning holds each time it reads the next files. A pool keeps what it dropped through one
	// more collection, so what the inserts left goes only with the second.
	heap := func() int64 {
		var stats runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}
	before, most := heap(), int64(0)
	require.NoError(t, r.runner.db.Callback().Query().After("gorm:query").Register("test:heap", func(tx *gorm.DB) {
		if tx.Statement.Table == "files" {
			most = max(most, heap())
		}
	}))
	lost, err := r.runner.planRebuilds(t.Context(), r.runner.db)
	require.NoError(t, err)
	require.Empty(t, lost)
	require.NoError(t, r.runner.db.Callback().Query().Remove("test:heap"))
	require.Less(t, (most-before)/count, int64(600), "bytes for each file")
	require.Len(t, r.needs(), 2*4-2)
	runtime.KeepAlive(positions)
	runtime.KeepAlive(files)
}

func TestRestoreRebuildsAcrossMediaKinds(t *testing.T) {
	f := newSeriesFixture(t, 2, 2, 64<<10)
	for _, kind := range []entity.MediaKind{onTape, onVolume, onDisc, onTape, onDisc} {
		f.member(kind, f.full()...)
	}
	f.close(onTape)
	for number := 1; number <= 5; number++ {
		f.lose(number)
		r := f.restore(false, f.paths(number)...)
		r.finish()
		r.check(r.paths...)
		f.heal()
	}

	// Each kind is a source of what the two members beside it lost.
	f.lose(2, 3)
	r := f.restore(false, f.paths(2, 3)...)
	r.finish()
	r.check(r.paths...)
}

func TestRestoreReadsCopiesAndRebuildSourcesInOnePass(t *testing.T) {
	// The Job loads member 4 for its own copies, and the rebuild of member 3 prefers it.
	f := newSeriesFixture(t, 2, 2, 64<<10)
	for range 5 {
		f.member(onTape, f.full()...)
	}
	f.close(onTape)
	f.lose(3)
	r := f.restore(false, f.paths(3, 5)...)
	require.Contains(t, r.needs(), 5)
	for _, media := range r.media(false) {
		if media.MediaId == f.members[4].media.ID {
			require.Greater(t, media.FileCount, media.RebuildFileCount)
			require.NotZero(t, media.RebuildFileCount)
		}
	}
	require.Empty(t, r.load(5).Error)
	require.NotContains(t, r.needs(), 5)
	r.finish()
	r.check(r.paths...)
}

func TestRestoreNeverAddsASourceTwice(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	paths := f.paths(3)
	f.lose(3)
	r := f.restore(false, paths...)
	needs := r.needs()
	require.Empty(t, r.load(needs[0]).Error)

	// The process ends after the next results are durable and before the Job database names them.
	crash := errors.New("the process ends")
	require.NoError(t, r.runner.db.Callback().Update().Before("gorm:update").Register("test:crash", func(tx *gorm.DB) {
		if tx.Statement.Table == "copies" {
			if values, ok := tx.Statement.Dest.(map[string]any); ok && values["held"] == true {
				_ = tx.AddError(crash)
			}
		}
	}))
	job := r.load(needs[1])
	require.Contains(t, job.Error, crash.Error())
	require.Contains(t, r.needs(), needs[1])
	require.NoError(t, r.runner.db.Callback().Update().Remove("test:crash"))
	var files []File
	require.NoError(t, r.runner.db.Find(&files).Error)
	for _, file := range files {
		if file.Rebuild.Generation != 0 {
			require.FileExists(t, filepath.Join(f.parityScratch, fmt.Sprintf("restore-%d", r.id), resultName(file.ItemID, file.Rebuild.Generation)))
		}
	}

	// What an interrupted write left goes, and a new process continues from the recorded results.
	stale := filepath.Join(f.parityScratch, fmt.Sprintf("restore-%d", r.id), ".tmp_1")
	require.NoError(t, os.WriteFile(stale, []byte("partial"), 0o600))
	r.restart()
	r.finish()
	r.check(paths...)
}

func TestRestoreRebuildsBesideACopyWithAnIOError(t *testing.T) {
	// An I/O error does not decide the copy's health, so its Media stays a choice beside the rebuild.
	f := written(t, 2, 2, 5, 64<<10)
	path := f.paths(3)[0]
	r := f.restore(false, path)
	require.Equal(t, []int{3}, r.needs())
	candidates, err := r.runner.copyCandidates(t.Context(), []*Copy{r.copyOf(path)})
	require.NoError(t, err)
	require.NoError(t, r.runner.observeReadFailure(t.Context(), candidates[0], &os.PathError{Op: "read", Path: path, Err: syscall.EIO}))
	_, err = r.runner.settleRebuilds(t.Context(), true)
	require.NoError(t, err)
	require.Equal(t, healthy, f.position(path).HealthStatus)
	require.Equal(t, []int{3, 4, 5}, r.needs())
	require.Empty(t, r.load(4).Error)
	require.Equal(t, []int{3, 5}, r.needs())

	// The copy reads this time, which settles the rebuild too.
	require.Empty(t, r.load(3).Error)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, r.settled().Status)
	r.check(path)

	// Its bytes rebuild another file only when nothing else does.
	r = f.restore(false, path)
	require.NoError(t, r.runner.db.Model(&Copy{}).Where("1 = 1").Update("failed", true).Error)
	other := f.paths(2)[1]
	planner := r.runner.newRebuildPlanner()
	require.NoError(t, planner.suspectCopies(t.Context(), r.runner.db))
	require.NotEmpty(t, planner.suspect)
	f.lose(2)
	for _, test := range []struct {
		lost  int
		retry bool
		want  bool
	}{{0, false, true}, {4, false, false}, {4, true, true}} {
		if test.lost != 0 {
			f.lose(test.lost)
		}
		planner := r.runner.newRebuildPlanner()
		require.NoError(t, planner.suspectCopies(t.Context(), r.runner.db))
		found, _, err := planner.prepare(t.Context(), f.position(other).Signature, test.retry)
		require.NoError(t, err)
		require.Equal(t, test.want, found != nil, "%+v", test)
	}
}

// copyOf returns the first candidate of a file.
func (r *seriesRestore) copyOf(path string) *Copy {
	r.t.Helper()
	var copy Copy
	require.NoError(r.t, r.runner.db.Where("placement_path = ?", path).Order("id").First(&copy).Error)
	return &copy
}

func TestRestoreReplacesADamagedScratchShard(t *testing.T) {
	// The first member's second data shard is still local, and nothing else gives it.
	f := newSeriesFixture(t, 2, 2, 64<<10)
	f.member(onVolume, f.full()...)
	f.idle()
	f.lose(1)
	name := filepath.Join(f.dataScratch, fmt.Sprintf("series-%d", f.series.ID), "data-1-2")
	file, err := os.OpenFile(name, os.O_RDWR, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("damage"), 30_000)
	require.NoError(t, errors.Join(err, file.Close()))
	r := f.restore(false, f.paths(1)...)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, r.settled().Status)
	require.EqualValues(t, 1, r.summary().VerifiedFiles)
	require.EqualValues(t, 2, r.summary().FailedFiles)
	r.check(r.paths[0])
}

func TestRestoreCancelsAMediaOperationThatRebuilds(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	paths := f.paths(3)
	f.lose(3)
	r := f.restore(false, paths...)
	needs := r.needs()
	require.Empty(t, r.load(needs[0]).Error)

	// The operator cancels while the first result is recorded; what is recorded stays.
	entered := make(chan struct{}, 1)
	require.NoError(t, r.runner.db.Callback().Update().Before("gorm:update").Register("test:cancel", func(tx *gorm.DB) {
		if values, ok := tx.Statement.Dest.(map[string]any); ok && tx.Statement.Table == "copies" && values["held"] == true {
			select {
			case entered <- struct{}{}:
				_ = f.exe.Cancel(r.id)
			default:
			}
		}
	}))
	job := r.load(needs[1])
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Equal(t, "Cancelled by the operator", job.Error)
	require.NoError(t, r.runner.db.Callback().Update().Remove("test:cancel"))

	// Files that had their last source need no Media any more, which a request without one completes.
	r.finishWithoutMedia()
	r.check(paths...)
}

// finishWithoutMedia is finish for a Job whose last operation did not settle.
func (r *seriesRestore) finishWithoutMedia() {
	r.t.Helper()
	for _, number := range r.needs() {
		require.Empty(r.t, r.load(number).Error)
	}
	job := r.settled()
	if job.Status == entity.JobStatus_JOB_STATUS_READY {
		_, err := (&service{exe: r.exe}).RestoreMedia(context.Background(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true})
		require.NoError(r.t, err)
		job = r.settled()
	}
	require.Equal(r.t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
}

func TestRestoreWithoutMediaTriesTheScratchDirectoriesAgain(t *testing.T) {
	f := newSeriesFixture(t, 2, 2, 64<<10)
	f.member(onVolume, f.files(10_000, 20_000)...)
	f.lose(1)

	// The destination refuses the files at the end of preparation.
	require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o500))
	r := f.restore(false, f.paths(1)...)
	require.NoError(t, os.Chmod(f.exe.Paths().Target, 0o700))
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, r.settled().Status)
	require.EqualValues(t, 2, r.summary().PendingFiles)
	require.Empty(t, r.needs())
	require.Contains(t, r.items()[r.paths[0]].ResultMessage, "permission denied")
	_, err := (&service{exe: r.exe}).RestoreMedia(t.Context(), &entity.RestoreMediaRequest{Id: r.id, WithoutMedia: true, Target: &entity.ReadMediaTarget{}})
	require.ErrorIs(t, err, executor.ErrInvalidRequest)
	r.finishWithoutMedia()
	r.check(r.paths...)
}

func TestRestoreFollowsShardsFromScratchToMedia(t *testing.T) {
	// The rebuild of member 1 uses a parity shard that is still local when it is planned.
	f := newSeriesFixture(t, 3, 2, 64<<10)
	for range 3 {
		f.member(onVolume, f.full()...)
	}
	f.idle()
	f.lose(1)
	path := f.paths(1)[0]
	r := f.restore(false, path)
	needs := r.needs()
	require.NotEmpty(t, needs)
	require.Empty(t, r.load(needs[0]).Error)

	// The next members take the parity shards along; the rebuild keeps what it holds.
	generation := r.results()
	for range 3 {
		f.member(onVolume, f.full()...)
	}
	f.idle()
	if len(generation) > 0 {
		require.Equal(t, generation, r.results())
	}
	for range 3 {
		if job := r.settled(); job.Status == entity.JobStatus_JOB_STATUS_COMPLETED {
			break
		}
		needs := r.needs()
		if len(needs) == 0 {
			r.finishWithoutMedia()
			break
		}
		r.load(needs[0])
	}
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, r.settled().Status)
	r.check(path)
}

func TestDeletingARestoreRemovesItsIntermediateResults(t *testing.T) {
	f := written(t, 2, 2, 5, 64<<10)
	f.lose(3)
	r := f.restore(false, f.paths(3)...)
	require.Empty(t, r.load(r.needs()[0]).Error)
	require.NotEmpty(t, r.results())
	_, err := f.exe.DeleteJobs(t.Context(), false, r.id)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(f.parityScratch, fmt.Sprintf("restore-%d", r.id)))
}
