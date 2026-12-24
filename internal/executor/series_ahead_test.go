package executor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// aheadWrite appends length bytes to a member's data area and leaves the write open, once the group that its
// first data shard completes is computed.
func (f *seriesFixture) aheadWrite(hold *SeriesHold, mediaID int64, length int) (*DataArea, []byte) {
	f.t.Helper()
	// No computation starts ahead while another of the series runs, such as the one holding it starts.
	f.idle()
	area, err := hold.OpenDataArea(context.Background(), mediaID)
	require.NoError(f.t, err)
	content := f.random(length)
	require.NoError(f.t, area.Append(content))
	m := f.exe.series
	for held := false; !held; time.Sleep(time.Millisecond) {
		m.mu.Lock()
		computation := m.activity(f.series.ID).computation
		held = computation != nil && computation.held
		m.mu.Unlock()
		require.NotNil(f.t, computation)
	}
	return area, content
}

// unfinished returns the names of the local files that are not complete.
func (f *seriesFixture) unfinished() (temporary []string) {
	for name := range f.files() {
		if strings.HasSuffix(name, ".tmp") {
			temporary = append(temporary, name)
		}
	}
	return temporary
}

func TestSeriesComputesAGroupWhileItsMemberIsWritten(t *testing.T) {
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 2, 5<<19, false)
	hold := f.hold()
	for number := 1; number <= 3; number++ {
		member := f.next(hold)

		// The write goes on: the parity shards keep their temporary names, and nothing is reported as running.
		area, content := f.aheadWrite(hold, member.ID, 5<<19+1000)
		require.Len(t, f.unfinished(), 2)
		progress, err := f.exe.SeriesComputation(f.series.ID)
		require.NoError(t, err)
		require.Nil(t, progress)

		// Recording the write completes them, while the member keeps its data shards for a later write.
		_, err = area.Record(ctx, volumePlace("data", "ahead.tar.zst"), false)
		require.NoError(t, err)
		require.NoError(t, area.Close())
		f.areas[number] = content
		f.idle()
		require.Empty(t, f.unfinished())
		f.checkLocal(number)
		require.Contains(t, f.files(), "data-"+string(rune('0'+number))+"-1")
		hold = f.hold()
		f.checkLocal(number)
		f.write(hold, member, 70_000, false)

		// Sealing computes nothing again; waiting ends once the data shards of the group are gone.
		require.NoError(t, hold.Seal(ctx))
		require.NoError(t, hold.Wait(ctx, number, func(SeriesProgress) { t.Error("the group is computed again") }))
		require.NotContains(t, f.files(), "data-"+string(rune('0'+number))+"-1")
	}
}

func TestSeriesDropsWhatAWriteDidNotKeep(t *testing.T) {
	for name, end := range map[string]func(f *seriesFixture, area *DataArea) error{
		"cut below the shard": func(_ *seriesFixture, area *DataArea) error { return area.Truncate(5<<19 - 1) },
		"ended unrecorded":    func(_ *seriesFixture, area *DataArea) error { return area.Close() },
		"server stops":        func(f *seriesFixture, _ *DataArea) error { f.stop(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newSeriesFixture(t, 2, 1, 5<<19, true)
			hold := f.hold()
			member := f.next(hold)
			area, _ := f.aheadWrite(hold, member.ID, 5<<19+1000)
			require.NoError(t, end(f, area))
			f.idle()
			require.Empty(t, f.unfinished())
			require.NoFileExists(t, filepath.Join(f.parity, "parity-1-1"))
			require.NoError(t, area.Close())

			// Other content takes the place of what was cut, and its parity is that of the new bytes.
			f.restart()
			hold = f.hold()
			f.write(hold, member, 5<<19+5000, true)
			require.NoError(t, hold.Wait(ctx, 1, nil))
			f.checkLocal(1)
		})
	}
}

func TestSeriesComputesAheadOnlyWithinTheFreeSpace(t *testing.T) {
	// On one shared disk the rest of the member's data area has the first claim to the space.
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 1, 5<<19, true)
	hold := f.hold()
	member := f.next(hold)
	f.exe.UseFreeBytes(func(string) (int64, error) { return 2 * 5 << 19, nil })
	area, err := hold.OpenDataArea(ctx, member.ID)
	require.NoError(t, err)
	content := f.random(5<<19 + 1)
	f.exe.UseFreeBytes(func(string) (int64, error) { return 2*5<<19 - 2, nil })
	require.NoError(t, area.Append(content))
	f.idle()
	require.Empty(t, f.unfinished())

	// The group is computed once the member is sealed, as without a computation ahead.
	_, err = area.Record(ctx, volumePlace("data", "ahead.tar.zst"), true)
	require.NoError(t, err)
	require.NoError(t, area.Close())
	f.areas[1] = content
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.checkLocal(1)
}

func TestSeriesComputesAheadForAnUnregisteredMember(t *testing.T) {
	// LTFS Tapes and Discs register a member only when the write ends.
	ctx := context.Background()
	f := newSeriesFixture(t, 2, 1, 5<<19, false)
	hold := f.hold()
	number, shards, err := hold.NextMember(ctx)
	require.NoError(t, err)
	area, content := f.aheadWrite(hold, 0, 5<<19+1000)
	require.NoFileExists(t, filepath.Join(f.parity, "parity-1-1"))
	member := f.register(hold, number, shards, false)
	area.Bind(member.ID)
	_, err = area.Record(ctx, volumePlace("data", "ahead.tar.zst"), true)
	require.NoError(t, err)
	require.NoError(t, area.Close())
	f.areas[number] = content
	require.NoError(t, hold.Wait(ctx, 1, nil))
	f.checkLocal(1)
	number, _, err = hold.NextMember(ctx)
	require.NoError(t, err, "a computed group is no sign that the series is closing")
	require.Equal(t, 2, number)
}
