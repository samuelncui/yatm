package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestEntryPersistenceBoundsSQLIndependentlyOfResultBatch(t *testing.T) {
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "entries.db"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { require.NoError(t, sqlDB.Close()) }()
	require.NoError(t, db.AutoMigrate(&Entry{}))
	r := &runner{db: db}

	// A valid large result batch exceeds SQLite's parameter limit as one INSERT.
	rows := make([]*Entry, 2000)
	for i := range rows {
		rows[i] = &Entry{ID: int64(i + 1), Path: fmt.Sprintf("file-%04d", i), ObservedSize: int64(i)}
	}
	require.NoError(t, db.CreateInBatches(rows, batchSize).Error)
	for _, row := range rows {
		row.ObservedSize++
	}
	require.NoError(t, r.saveEntries(context.Background(), rows, readColumns...))
	var totals struct{ Count, Size int64 }
	require.NoError(t, db.Model(&Entry{}).Select("COUNT(*) AS count, SUM(observed_size) AS size").Scan(&totals).Error)
	require.EqualValues(t, len(rows), totals.Count)
	require.EqualValues(t, len(rows)*(len(rows)+1)/2, totals.Size)
}

// Preview records its failure while the read and the publication still hold the entry as they loaded it.
func TestEntrySavesKeepAConcurrentPreviewError(t *testing.T) {
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "entries.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	require.NoError(t, db.AutoMigrate(&Entry{}))
	r := &runner{db: db, job: &executor.Job{}, progress: executor.NewProgress(), logger: logrus.New()}
	require.NoError(t, db.Create([]*Entry{
		{ID: 1, LocationID: 1, Path: "read", ObservedUnread: true},
		{ID: 2, LocationID: 1, Path: "failed", ObservedUnread: true},
		{ID: 3, LocationID: 1, Path: "published"},
	}).Error)
	load := func() map[int64]*Entry {
		var rows []*Entry
		require.NoError(t, db.Order("id").Find(&rows).Error)
		byID := make(map[int64]*Entry, len(rows))
		for _, row := range rows {
			byID[row.ID] = row
		}
		return byID
	}

	// The writers load first, then Preview records on its own copy of each row.
	held := load()
	for _, row := range load() {
		require.NoError(t, r.recordPreviewFailure(ctx, row, "no decoder"))
	}

	// A successful read, a failed one and a publication save their results.
	stream := &contentStream{runner: r}
	held[1].ObservedUnread, held[1].ObservedSize = false, 5
	require.NoError(t, stream.writeBatch(ctx, []contentWrite{{row: held[1]}, {row: held[2], cause: os.ErrNotExist}}))
	publication := &locationStage{runner: r}
	require.NoError(t, publication.recordPublished(ctx, 1)([]*library.FileLocation{{Path: "published", FileID: 9}}))
	saved := load()
	require.EqualValues(t, 5, saved[1].ObservedSize)
	require.False(t, saved[2].ObservedUnread)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISSING, saved[2].MatchedFinding)
	require.NotEmpty(t, saved[2].ObservedDetail.GetFailure())
	require.True(t, saved[3].Published)
	for id, row := range saved {
		require.Equal(t, "no decoder", row.PreviewError, "entry %d", id)
	}
}
