package restore

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

// pageCopyRows pages every pending copy of one Media through loadCopyRows in keyset order, limit
// rows at a time, with the cursor taken from the last row as production does.
func pageCopyRows(ctx context.Context, runner *jobRestoreRunner, mediaID int64, limit int) ([]*Copy, error) {
	var copies []*Copy
	var cursorOrder []byte
	var cursorPath string
	var cursorID int64
	for {
		page, err := runner.loadCopyRows(ctx, mediaID, cursorOrder, cursorPath, cursorID, limit)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			return copies, nil
		}
		copies = append(copies, page...)
		last := page[len(page)-1]
		cursorOrder, cursorPath, cursorID = last.PlacementOrder, last.PlacementPath, last.ID
	}
}

// BenchmarkRestoreCopyPaging measures paging the pending copies of one random-access Media, whose
// copies have no placement order, beside copies of another Media and finished copies.
func BenchmarkRestoreCopyPaging(b *testing.B) {
	for _, count := range []int{10_000, 100_000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			db, err := resource.OpenSQLite(filepath.Join(b.TempDir(), "state.db"))
			require.NoError(b, err)
			require.NoError(b, db.AutoMigrate(&executor.JobRecord{}, &Config{}, &Media{}, &Copy{}, &File{}))
			copies := make([]*Copy, 0, count)
			for index := 0; index < count; index++ {
				status := entity.CopyStatus_COPY_STATUS_PENDING
				if index%5 == 0 {
					status = entity.CopyStatus_COPY_STATUS_COMPLETED
				}
				copies = append(copies, &Copy{
					ItemID: int64(index + 1), MediaID: int64(index%2 + 1), Status: status,
					PlacementPath: fmt.Sprintf("dir%03d/file%06d", index%97, index),
				})
			}
			require.NoError(b, db.CreateInBatches(copies, 1000).Error)
			runner := &jobRestoreRunner{db: db}
			ctx := context.Background()
			var pending int64
			require.NoError(b, db.Model(&Copy{}).
				Where("media_id = ? AND status = ?", 1, entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				copies, err := pageCopyRows(ctx, runner, 1, batchSize)
				require.NoError(b, err)
				require.Len(b, copies, int(pending))
			}
			b.ReportMetric(float64(pending), "rows/op")
		})
	}
}
