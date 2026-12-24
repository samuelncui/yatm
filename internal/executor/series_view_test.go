package executor

import (
	"context"
	"io/fs"
	"testing"

	"github.com/samuelncui/yatm/internal/parity"
	"github.com/stretchr/testify/require"
)

func TestSeriesViewReadsScratchWhileAnotherJobWrites(t *testing.T) {
	// A Restore looks at the series between two writes of its last member.
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 2, 3<<20, false)
	hold := f.hold()
	member := f.next(hold)
	f.write(hold, member, 1<<20+500, false)
	view, err := f.exe.ViewSeries(ctx, f.series.ID)
	require.NoError(t, err)
	shard := parity.DataShard{Member: 1, Index: 1}
	require.True(t, view.LocalData(shard))
	require.Empty(t, view.Parity(1))
	reader, err := view.OpenData(ctx, shard)
	require.NoError(t, err)

	// The next write continues the last block, whose CRC32C the reader expects at its old end.
	f.write(hold, member, 1<<20, false)
	got := make([]byte, 1<<20+500)
	_, err = reader.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, f.areas[1][:len(got)], got)
	require.NoError(t, reader.Close())

	// Sealing computes the member's first group, whose parity shards replace the data shard there.
	f.next(hold)
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.idle()
	_, err = view.OpenData(ctx, shard)
	require.ErrorIs(t, err, fs.ErrNotExist)
	view, err = f.exe.ViewSeries(ctx, f.series.ID)
	require.NoError(t, err)
	require.False(t, view.LocalData(shard))
	records := view.Parity(1)
	require.Len(t, records, 2)
	for index, record := range records {
		require.Equal(t, index+1, record.ShardIndex)
		require.NotEmpty(t, record.DataShards.DataShards)

		// The first is on member 2 by now, the second one only local.
		local := parity.ParityShard{Group: 1, Index: record.ShardIndex}
		require.Equal(t, index == 1, view.LocalParity(local))
		require.Equal(t, index == 0, record.MediaID != 0)
	}
	reader, err = view.OpenParity(ctx, parity.ParityShard{Group: 1, Index: 2})
	require.NoError(t, err)
	got = make([]byte, records[1].PayloadBytes)
	_, err = reader.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, f.want(1)[1], got)
	require.NoError(t, reader.Close())
}
