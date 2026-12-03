package restore

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

func TestRestoreCopyPagingKeepsPathOrderAcrossPages(t *testing.T) {
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&executor.JobRecord{}, &Config{}, &Media{}, &Copy{}, &File{}))

	// Copies of a random-access Media have no placement order: their paths and then ids order them.
	// Another Media and finished copies sit between them.
	var want []int64
	copies := make([]*Copy, 0, 60)
	for index := 0; index < 60; index++ {
		path := fmt.Sprintf("dir%02d/file%02d", (index*7)%11, index)
		status, mediaID := entity.CopyStatus_COPY_STATUS_PENDING, int64(1)
		if index%5 == 0 {
			status = entity.CopyStatus_COPY_STATUS_COMPLETED
		}
		if index%3 == 0 {
			mediaID = 2
		}
		copies = append(copies, &Copy{ItemID: int64(index + 1), MediaID: mediaID, Status: status, PlacementPath: path})
	}
	// A shared path breaks the tie by id.
	copies = append(copies,
		&Copy{ItemID: 101, MediaID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, PlacementPath: "dir00/twin"},
		&Copy{ItemID: 102, MediaID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, PlacementPath: "dir00/twin"},
	)
	require.NoError(t, db.Create(&copies).Error)
	for _, copy := range copies {
		if copy.MediaID == 1 && copy.Status == entity.CopyStatus_COPY_STATUS_PENDING {
			want = append(want, copy.ID)
		}
	}
	sort.SliceStable(want, func(i, j int) bool {
		a, b := byID(copies, want[i]), byID(copies, want[j])
		return a.PlacementPath < b.PlacementPath || a.PlacementPath == b.PlacementPath && a.ID < b.ID
	})

	for _, limit := range []int{1, 7, 1000} {
		paged, err := pageCopyRows(context.Background(), &jobRestoreRunner{db: db}, 1, limit)
		require.NoError(t, err)
		got := make([]int64, 0, len(paged))
		for _, copy := range paged {
			got = append(got, copy.ID)
		}
		require.Equal(t, want, got, "limit=%d", limit)
	}
}

func byID(copies []*Copy, id int64) *Copy {
	for _, copy := range copies {
		if copy.ID == id {
			return copy
		}
	}
	return nil
}
