//go:build linux || darwin

package archive_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// shardItems describes the Job's parity shards as closing Media, group, index and whether each is written.
func (l *seriesLab) shardItems(id int64) (items []string) {
	l.t.Helper()
	for _, item := range l.items(id) {
		require.Nil(l.t, item.File)
		written := item.Status == entity.CopyStatus_COPY_STATUS_SUBMITTED
		require.Equal(l.t, written, item.MediaId != nil)
		items = append(items, fmt.Sprintf("%d:%d-%d %t", item.ParityShard.ClosingMedia, item.ParityShard.Group, item.ParityShard.Index, written))
	}
	return items
}

func (l *seriesLab) requireClosed(series int64) {
	l.t.Helper()
	value, err := l.lib.GetSeries(l.t.Context(), series)
	require.NoError(l.t, err)
	require.NotNil(l.t, value.ClosedAtNS)
	for _, kind := range []string{"data", "parity"} {
		require.NoDirExists(l.t, filepath.Join(l.root, "scratch", kind, fmt.Sprintf("series-%d", series)))
	}
}

func TestSeriesCloses(t *testing.T) {
	const k, m = 2, 2
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("closing", k, m, 256*kib)
	refuse := func(code codes.Code, message string, change func(*entity.CreateArchiveJobRequest)) {
		t.Helper()
		request := &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{CloseSeriesId: proto.Int64(series.ID)}}
		if change != nil {
			change(request)
		}
		_, err := l.archives.Create(t.Context(), request)
		require.Equal(t, code, status.Code(err), "%v", err)
		require.ErrorContains(t, err, message)
	}
	refuse(codes.InvalidArgument, "has no data member to protect", nil)
	refuse(codes.NotFound, "get Media series failed", func(request *entity.CreateArchiveJobRequest) { request.Spec.CloseSeriesId = proto.Int64(99) })
	refuse(codes.InvalidArgument, "not both", func(request *entity.CreateArchiveJobRequest) { request.Spec.TargetMediaCount = proto.Uint32(1) })
	refuse(codes.InvalidArgument, "not both", func(request *entity.CreateArchiveJobRequest) {
		request.Spec.Selections = []*entity.FileSelection{{Target: &entity.FileSelection_Location{Location: &entity.LocationSelection{LocationId: l.location}}}}
	})
	refuse(codes.InvalidArgument, "no files to preview", func(request *entity.CreateArchiveJobRequest) {
		request.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY
	})

	// A Job that closes the series lists the parity shards no Media holds. It has no options that a later
	// Archive could start from, and is the only one of its series.
	l.complete(l.archive(300*kib), tapeTarget("SER001", series.ID))
	files := l.archive(400 * kib)
	l.complete(files, tapeTarget("SER002", series.ID))
	id := l.closeJob(series.ID)
	require.Equal(t, []string{"1:2-1 false", "1:3-1 false", "2:1-2 false", "2:2-2 false", "2:3-2 false"}, l.shardItems(id))
	progress := l.progress(id)
	require.Equal(t, series.ID, progress.GetCloseSeriesId())
	require.EqualValues(t, 1, progress.NextClosingMedia)
	require.EqualValues(t, 5, progress.Progress.TotalFileCount)
	require.Nil(t, progress.DefaultSeriesId)
	refuse(codes.FailedPrecondition, fmt.Sprintf("Archive Job %d already closes series_id=%d", id, series.ID), nil)
	creation, err := l.archives.GetCreation(t.Context(), &entity.GetArchiveJobCreationRequest{Id: id})
	require.NoError(t, err)
	require.Empty(t, creation.UnavailableReason)
	require.True(t, proto.Equal(&entity.CreateArchiveJobRequest{PreviewPolicy: entity.PreviewPolicy_PREVIEW_POLICY_NONE,
		Spec: &entity.ArchiveJobSpec{CloseSeriesId: proto.Int64(series.ID)}}, creation.Request), "%v", creation.Request)
	latest, err := l.archives.GetCreation(t.Context(), &entity.GetArchiveJobCreationRequest{Latest: true})
	require.NoError(t, err)
	require.Len(t, latest.Request.Spec.Selections, 1)

	// Its Media are new ones whose series the Job names.
	for _, target := range []*entity.ArchiveMediaTarget{tapeTarget("SER003", series.ID), appendTo(tapeTarget("SER002", 0))} {
		_, err := l.archives.WriteMedia(t.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.ErrorContains(t, err, "writes only new Media, whose series it names itself")
	}

	// Until closing begins the series takes data, and the Job then has the shards of the new end.
	l.complete(l.archive(100*kib), tapeTarget("SER003", series.ID))

	// Closing begins with the first write even when that writes nothing: no data member is accepted then.
	l.onWrite("CLO001", 5, func() { require.NoError(t, l.exe.Cancel(id)) })
	require.Equal(t, "Cancelled by the operator", l.write(id, tapeTarget("CLO001", 0)).Error)
	l.onCommand = nil
	require.Len(t, l.members(series.ID), 3)
	require.True(t, sealed(l.last(series.ID)))
	require.Equal(t, []string{"1:3-1 false", "1:4-1 false", "2:2-2 false", "2:3-2 false", "2:4-2 false"}, l.shardItems(id))
	late := l.archive(kib)
	require.Contains(t, l.write(late, tapeTarget("SER004", series.ID)).Error, `closing series 1 "closing" has begun`)
	require.Contains(t, l.write(late, appendTo(tapeTarget("SER003", series.ID))).Error, "is sealed in its series")

	// The first closing Media holds the first parity shards; another Job writes what the deleted one left.
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(id, tapeTarget("CLO001", 0)).Status)
	first := l.last(series.ID)
	require.EqualValues(t, 4, *first.SeriesNumber)
	require.True(t, first.Profile.Series.Closing)
	require.True(t, sealed(first))
	require.Equal(t, []string{"1:3-1 true", "1:4-1 true", "2:2-2 false", "2:3-2 false", "2:4-2 false"}, l.shardItems(id))
	progress = l.progress(id)
	require.EqualValues(t, 2, progress.NextClosingMedia)
	require.EqualValues(t, 2, progress.Progress.CopiedFileCount)
	require.Contains(t, l.write(late, appendTo(tapeTarget("CLO001", 0))).Error, "is a closing Media of its series and holds only parity shards")
	require.Contains(t, l.write(late, tapeTarget("SER004", series.ID)).Error, "has begun")
	_, err = l.jobs.Delete(t.Context(), &entity.DeleteJobsRequest{Ids: []int64{id}})
	require.NoError(t, err)
	id = l.closeJob(series.ID)
	require.Equal(t, []string{"2:2-2 false", "2:3-2 false", "2:4-2 false"}, l.shardItems(id))
	require.EqualValues(t, 2, l.progress(id).NextClosingMedia)

	// The last one may be of any kind; it closes the series and completes the Job.
	l.complete(id, discTarget(l.disc(0), 0, true))
	require.Equal(t, []string{"2:2-2 true", "2:3-2 true", "2:4-2 true"}, l.shardItems(id))
	require.Zero(t, l.progress(id).NextClosingMedia)
	l.requireClosed(series.ID)
	require.Equal(t, 4, l.verify(series.ID), "every parity group with data is on Media")
	refuse(codes.InvalidArgument, "is closed", nil)
	require.Contains(t, l.write(late, tapeTarget("SER004", series.ID)).Error, "is closed")
}

func TestSeriesClosesOnEveryKind(t *testing.T) {
	// One data member gives closing Media r one shard per group with data, whatever Media they are on.
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	for index, target := range []func(int) *entity.ArchiveMediaTarget{
		func(number int) *entity.ArchiveMediaTarget { return tapeTarget(fmt.Sprintf("CLO%03d", number), 0) },
		func(number int) *entity.ArchiveMediaTarget { return ltfsTarget(fmt.Sprintf("LTO%03d", number), 0) },
		func(number int) *entity.ArchiveMediaTarget {
			return volumeSeriesTarget(l.blankDisk(fmt.Sprintf("closing%d", number)), 0)
		},
		func(number int) *entity.ArchiveMediaTarget { return discTarget(l.disc(number), 0, number%2 == 0) },
	} {
		series := l.series(fmt.Sprintf("kind %d", index), 3, 2, 128*kib)
		l.complete(l.archive(200*kib), tapeTarget(fmt.Sprintf("DAT%03d", index), series.ID))
		id := l.closeJob(series.ID)
		require.Equal(t, entity.JobStatus_JOB_STATUS_READY, l.write(id, target(1)).Status)
		l.complete(id, target(2))
		l.requireClosed(series.ID)
		require.Equal(t, 3, l.verify(series.ID))
		require.Len(t, l.members(series.ID), 3)
	}
}

func TestSeriesClosesWithoutAnythingLeftToWrite(t *testing.T) {
	// A stop right before the series' end leaves every parity shard on Media. A new Job only ends it.
	l := openSeriesLab(t, realDir(t, t.TempDir()))
	series := l.series("ended", 1, 1, 128*kib)
	l.complete(l.archive(50*kib), tapeTarget("SER001", series.ID))
	l.complete(l.closeJob(series.ID), tapeTarget("CLO001", 0))
	require.NoError(t, l.db.Model(&library.MediaSeries{}).Where("id = ?", series.ID).Update("closed_at_ns", nil).Error)
	created, err := l.archives.Create(t.Context(), &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{CloseSeriesId: &series.ID}})
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, l.wait(created.Job.Id).Status)
	require.Empty(t, l.items(created.Job.Id))
	l.requireClosed(series.ID)

	// A Job that was stopped after the end completes with its next write, which needs no Media.
	other := l.series("job behind", 1, 1, 128*kib)
	l.complete(l.archive(50*kib), tapeTarget("SER002", other.ID))
	id := l.closeJob(other.ID)
	l.onCommand = nil
	l.complete(id, tapeTarget("CLO002", 0))
	bundle := filepath.Join(l.root, "work", "jobs", fmt.Sprint(id), "state.db")
	require.FileExists(t, bundle)
	require.NoError(t, l.rewind(bundle))
	l = l.reopen()
	l.complete(id, tapeTarget("CLO003", 0))
	require.Empty(t, l.tapes["CLO003"].Records)
	require.Equal(t, []string{"1:1-1 true"}, l.shardItems(id))
	require.NoError(t, os.RemoveAll(filepath.Join(l.root, "tapes")))
}
