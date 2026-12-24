//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

// importSeriesMembers records a 1+1 Media series with two Volume members and the parity shard of the
// first parity group through a Library import, because members are registered only by writes.
func importSeriesMembers(t *testing.T, ctx context.Context, connection *cliConnection, root string) {
	t.Helper()
	seriesID := int64(1)
	member := func(id, number int64) *library.Media {
		profile := entity.NewVolumeProfile("", false)
		profile.Series = &entity.SeriesMemberProfile{
			WriteState: entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED,
			DataObjects: []*entity.SeriesDataObject{{
				Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/data/1.tar.zst"}}, LengthBytes: 100,
			}},
			DataShards: []*entity.SeriesDataShard{{Index: 1, Group: number, ValidLengthBytes: 100}},
		}
		return &library.Media{ID: id, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "member-" + decimal(number),
			Name: "Member " + decimal(number), Profile: profile, CreatedAtNS: time.Now().UnixNano(), SeriesID: &seriesID, SeriesNumber: &number}
	}
	sum := sha256.Sum256([]byte("parity"))
	records := []struct {
		kind string
		data any
	}{
		{"media_series", &library.MediaSeries{ID: seriesID, Name: "Imported", StoredParams: &entity.SeriesParams{K: 1, M: 1, ShardSizeBytes: 1 << 20,
			Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256}, CreatedAtNS: time.Now().UnixNano()}},
		{"media", member(1, 1)},
		{"media", member(2, 2)},
		{"parity_shard", &library.ParityShard{ID: 1, SeriesID: seriesID, GroupNumber: 1, ShardIndex: 1, MediaID: 2,
			Place: &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: ".yatm/parity/1-1.tar.zst"}}, PayloadBytes: 100, SHA256: sum[:],
			DataShards: &entity.ParityGroupData{DataShards: []*entity.GroupDataShard{{MediaId: 1, SeriesNumber: 1, Index: 1, ValidLengthBytes: 100, Coefficient: 1}}}}},
	}

	// The format detector needs the record type as each line's first key, so the lines are written in order.
	lines := []string{`{"type":"header","format":"yatm-library-backup","version":1,"entities":["media_series","media","parity_shard"]}`}
	for _, record := range records {
		data, err := json.Marshal(record.data)
		require.NoError(t, err)
		lines = append(lines, `{"type":"`+record.kind+`","data":`+string(data)+`}`)
	}
	path := filepath.Join(root, "series-snapshot.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(append(lines, `{"type":"end"}`), "\n")+"\n"), 0o600))
	_, err := connection.run(ctx, "library", "import", "--input", path)
	require.NoError(t, err)
}

// cliExit returns the exit status of a failed CLI command.
func cliExit(t *testing.T, err error) int {
	t.Helper()
	var exit *exec.ExitError
	require.True(t, errors.As(err, &exit), "%v", err)
	return exit.ExitCode()
}

func TestCLIMediaSeries(t *testing.T) {
	connection, root := startVolumeInstallation(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Register a series with two members.
	data := filepath.Join(root, "scratch", "data")
	importSeriesMembers(t, ctx, connection, root)

	// Creating takes 4+2 by default and sizes shards from the capacity; out-of-range k or m is refused.
	created := new(entity.CreateSeriesResponse)
	cliResult(t, ctx, connection, created, "media", "series", "create", "--name", "Yearly", "--capacity-bytes", "1500000000000")
	require.Equal(t, uint32(4), created.Series.K)
	require.Equal(t, uint32(2), created.Series.M)
	require.Equal(t, int64(1_500_000_000_000/6>>20<<20), created.Series.ShardSizeBytes)
	require.Nil(t, created.Series.ClosedAtNs)
	var err error
	for _, shards := range [][]string{{"--k", "255", "--m", "2"}, {"--k", "0"}} {
		_, err = connection.run(ctx, append([]string{"media", "series", "create", "--name", "Too wide", "--capacity-bytes", "1000000"}, shards...)...)
		require.ErrorContains(t, err, "invalid_argument")
		require.Equal(t, 2, cliExit(t, err))
	}

	// Listing searches names newest first and pages by before-id.
	listed := new(entity.ListSeriesResponse)
	cliResult(t, ctx, connection, listed, "media", "series", "list", "--limit", "1")
	require.True(t, listed.HasMore)
	require.Equal(t, created.Series.Id, listed.Series[0].Id)
	cliResult(t, ctx, connection, listed, "media", "series", "list", "--limit", "1", "--before-id", decimal(created.Series.Id))
	require.False(t, listed.HasMore)
	require.Equal(t, "Imported", listed.Series[0].Name)
	cliResult(t, ctx, connection, listed, "media", "series", "list", "--query", "YEAR")
	require.Len(t, listed.Series, 1)
	require.Equal(t, created.Series.Id, listed.Series[0].Id)

	// Showing lists the members with their parity on Media and the series' scratch use.
	seriesData := filepath.Join(data, "series-1")
	require.NoError(t, os.MkdirAll(seriesData, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(seriesData, "2-1"), make([]byte, 100), 0o644))
	shown := new(entity.InspectSeriesResponse)
	cliResult(t, ctx, connection, shown, "media", "series", "show", "1")
	require.Equal(t, "Imported", shown.Series.Name)
	require.Len(t, shown.Members, 2)
	require.Equal(t, []string{"Member 1", "Member 2"}, []string{shown.Members[0].Media.Name, shown.Members[1].Media.Name})
	require.Equal(t, []uint32{1, 0}, []uint32{shown.Members[0].GetParityOnMedia(), shown.Members[1].GetParityOnMedia()})
	require.Equal(t, int64(100), shown.GetDataShardScratchBytes())
	require.Zero(t, shown.GetParityShardScratchBytes())

	// A series with members cannot be deleted; deleting one member keeps it lost.
	_, err = connection.run(ctx, "media", "series", "delete", "1")
	require.ErrorContains(t, err, "failed_precondition")
	deleted := new(entity.DeleteMediaResponse)
	cliResult(t, ctx, connection, deleted, "media", "delete", "1")
	require.Equal(t, int64(1), deleted.LostMediaCount)
	require.Zero(t, deleted.MediaCount)
	media := new(entity.ListMediaResponse)
	cliResult(t, ctx, connection, media, "media", "get", "1")
	require.True(t, media.Media[0].Lost)
	require.Equal(t, int64(1), media.Media[0].SeriesNumber)
	require.DirExists(t, seriesData)

	// Deleting every member removes them and the series' scratch files; then the series and the created
	// one can be deleted.
	cliResult(t, ctx, connection, deleted, "media", "delete", "1", "2")
	require.Equal(t, int64(2), deleted.MediaCount)
	require.NoDirExists(t, seriesData)
	cliResult(t, ctx, connection, new(entity.DeleteSeriesResponse), "media", "series", "delete", "1")
	cliResult(t, ctx, connection, new(entity.DeleteSeriesResponse), "media", "series", "delete", decimal(created.Series.Id))
	cliResult(t, ctx, connection, listed, "media", "series", "list")
	require.Empty(t, listed.Series)
	_, err = connection.run(ctx, "media", "series", "show", "1")
	require.ErrorContains(t, err, "not_found")
}

// TestCLIMediaSeriesWrites writes a 1+1 series from its first member to its closing Media.
func TestCLIMediaSeriesWrites(t *testing.T) {
	connection, root := startVolumeInstallation(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	data, parity := filepath.Join(root, "scratch", "data"), filepath.Join(root, "scratch", "parity")
	require.NoError(t, os.MkdirAll(data, 0o755))
	require.NoError(t, os.MkdirAll(parity, 0o755))
	created := new(entity.CreateSeriesResponse)
	cliResult(t, ctx, connection, created, "media", "series", "create", "--name", "Yearly", "--k", "1", "--m", "1", "--capacity-bytes", decimal(4<<20))
	series := decimal(created.Series.Id)

	// Each Archive takes one directory of the Location.
	location := new(entity.CreateLocationResponse)
	cliResult(t, ctx, connection, location, "location", "create", "--name", "Originals", "--root", filepath.Join(root, "originals"))
	archive := func(name string) int64 {
		t.Helper()
		require.NoError(t, os.Mkdir(filepath.Join(root, "originals", name), 0o755))
		content := sha256.Sum256([]byte(name))
		require.NoError(t, os.WriteFile(filepath.Join(root, "originals", name, "file.bin"), content[:], 0o644))
		job := new(entity.CreateArchiveJobResponse)
		cliResult(t, ctx, connection, job, "archive", "create", "--location", decimal(location.Location.Id)+":"+name)
		waitCLIJob(t, ctx, connection, job.Job.Id, true)
		return job.Job.Id
	}
	format := func(job int64, name string, options ...string) string {
		t.Helper()
		device := connection.volumes.AddBlank(t, name)
		cliResult(t, ctx, connection, new(entity.WriteArchiveMediaResponse), append([]string{"archive", "write", "volume", "format", decimal(job),
			"--device", device, "--confirm-format", device, "--name", name}, options...)...)
		return device
	}

	// A FORMAT with --series starts a member, and an APPEND continues it without naming the series.
	first := archive("first")
	device := format(first, "member-1", "--series", series)
	waitCLIJob(t, ctx, connection, first, false)
	more := archive("more")
	progress := new(entity.GetArchiveJobProgressResponse)
	cliResult(t, ctx, connection, progress, "job", "progress", decimal(more))
	require.Equal(t, created.Series.Id, progress.GetDefaultSeriesId())
	cliResult(t, ctx, connection, new(entity.WriteArchiveMediaResponse), "archive", "write", "volume", "append", decimal(more), "--device", device)
	waitCLIJob(t, ctx, connection, more, false)
	second := archive("second")
	format(second, "member-2", "--series", series)
	waitCLIJob(t, ctx, connection, second, false)
	shown := new(entity.InspectSeriesResponse)
	cliResult(t, ctx, connection, shown, "media", "series", "show", series)
	require.Len(t, shown.Members, 2)
	require.Equal(t, entity.SeriesWriteState_SERIES_WRITE_STATE_SEALED, shown.Members[0].Media.WriteState)
	require.EqualValues(t, 1, shown.Members[0].GetParityOnMedia())

	// Closing is an Archive without files, whose items are the parity shards left to write.
	_, err := connection.run(ctx, "archive", "create", "--close-series", series, "--file-id", "0")
	require.Equal(t, 2, cliExit(t, err))
	closing := new(entity.CreateArchiveJobResponse)
	cliResult(t, ctx, connection, closing, "archive", "create", "--close-series", series)
	waitCLIJob(t, ctx, connection, closing.Job.Id, true)
	_, err = connection.run(ctx, "archive", "create", "--close-series", series)
	require.ErrorContains(t, err, "failed_precondition")
	items := new(entity.ListArchiveJobFilesResponse)
	cliResult(t, ctx, connection, items, "archive", "files", decimal(closing.Job.Id))
	require.Len(t, items.Items, 1)
	require.Nil(t, items.Items[0].File)
	require.EqualValues(t, 2, items.Items[0].ParityShard.Group)
	require.EqualValues(t, 1, items.Items[0].ParityShard.ClosingMedia)
	progress = new(entity.GetArchiveJobProgressResponse)
	cliResult(t, ctx, connection, progress, "job", "progress", decimal(closing.Job.Id))
	require.Equal(t, created.Series.Id, progress.GetCloseSeriesId())
	require.EqualValues(t, 1, progress.NextClosingMedia)
	_, err = connection.run(ctx, "archive", "write", "volume", "append", decimal(closing.Job.Id), "--device", device)
	require.ErrorContains(t, err, "invalid_argument")
	format(closing.Job.Id, "closing-1")
	waitCLIJob(t, ctx, connection, closing.Job.Id, false)

	// The closed series leaves the list of open ones and its scratch directories.
	listed := new(entity.ListSeriesResponse)
	cliResult(t, ctx, connection, listed, "media", "series", "list", "--open")
	require.Empty(t, listed.Series)
	cliResult(t, ctx, connection, shown, "media", "series", "show", series)
	require.NotNil(t, shown.Series.ClosedAtNs)
	require.Len(t, shown.Members, 3)
	require.True(t, shown.Members[2].Media.Closing)
	require.EqualValues(t, 1, shown.Members[1].GetParityOnMedia())
	for _, directory := range []string{data, parity} {
		require.NoDirExists(t, filepath.Join(directory, "series-"+series))
	}
}
