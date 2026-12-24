package scan

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestScanPagedReadsDoNotSort(t *testing.T) {
	// The entries of one scope, unread and in a storage order of their own.
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "entries.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	require.NoError(t, db.AutoMigrate(&Entry{}))
	r, scope := &runner{db: db, progress: executor.NewProgress()}, &Scope{LocationID: 1}
	rows := make([]*Entry, 5)
	for i := range rows {
		rows[i] = &Entry{ID: int64(i + 1), LocationID: 1, Path: fmt.Sprintf("file-%d", i), ObservedUnread: true, ObservedOrder: []byte{byte(9 - i)}}
	}
	require.NoError(t, r.saveEntries(ctx, rows))
	next := func(stream *contentStream) []int64 {
		page, err := stream.loadPage(ctx, 2)
		require.NoError(t, err)
		ids := make([]int64, 0, len(page))
		for _, row := range page {
			ids = append(ids, row.ID)
			stream.cursor, stream.cursorOrder, stream.cursorPath = row.ID, row.ObservedOrder, row.Path
		}
		return ids
	}

	// Only the first page in storage order sorts the entries, once per read.
	stored := &contentStream{runner: r, scope: scope, source: &contentSource{byStorage: true}}
	require.Equal(t, []int64{5, 4}, next(stored))
	resourcetest.CheckPagedReads(t, db, resourcetest.SortExcuse{Plan: "USING INDEX idx_entries_observed_order (observed_order>?)",
		Reason: "only the entries of one storage order are sorted by path"})
	require.Equal(t, []int64{3, 2}, next(stored))
	require.Equal(t, []int64{1}, next(stored))
	require.Empty(t, next(stored))

	// The other pages follow the manifest.
	listed := &contentStream{runner: r, scope: scope, source: &contentSource{}}
	require.Equal(t, []int64{1, 2}, next(listed))
	require.Equal(t, []int64{3, 4}, next(listed))
	require.NoError(t, r.eachEntry(ctx, scope, func(*Entry) error { return nil }))
	settled := newSettledRows()
	settled.finish(int64(len(rows)))
	require.NoError(t, r.eachPreviewEntry(ctx, scope, settled, func(context.Context, *Entry) error { return nil }))
}
