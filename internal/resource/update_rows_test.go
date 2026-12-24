package resource_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

type updatedRow struct {
	ID        int64  `gorm:"primaryKey"`
	Path      string `gorm:"uniqueIndex"`
	Signature []byte `gorm:"index"`
	Size      *int64
	Done      bool
	Detail    *entity.ScanObservedDetail `gorm:"type:blob"`
}

func TestUpdateRowsWritesOnlyTheNamedColumnsOfStoredRows(t *testing.T) {
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "job.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&updatedRow{}))
	stored := make([]*updatedRow, 0, 600)
	for index := range 600 {
		stored = append(stored, &updatedRow{Path: strings.Repeat("a", index+1), Signature: []byte("old")})
	}
	require.NoError(t, db.CreateInBatches(stored, 100).Error)

	// Every kind of value that a Job stores keeps its form, and columns that are not named keep their value.
	changed := make([]*updatedRow, 0, len(stored)+1)
	for _, row := range stored {
		size := row.ID * 2
		changed = append(changed, &updatedRow{ID: row.ID, Path: "ignored", Signature: []byte{0, 255, byte(row.ID)}, Size: &size, Done: row.ID%2 == 0,
			Detail: &entity.ScanObservedDetail{Mode: uint32(row.ID)}})
	}
	changed[5].Signature, changed[5].Size, changed[5].Detail = nil, nil, nil
	changed = append(changed, &updatedRow{ID: 9999, Signature: []byte("nobody")})
	plans := resourcetest.RecordPlans(t, db)
	require.NoError(t, resource.UpdateRows(db, changed, "id", "signature", "size", "done", "detail"))
	require.Contains(t, strings.Join(plans(), "\n"), "SEARCH updated_rows USING INTEGER PRIMARY KEY (rowid=?)")
	var after []*updatedRow
	require.NoError(t, db.Order("id").Find(&after).Error)
	require.Len(t, after, len(stored))
	for index, row := range after {
		require.Equal(t, stored[index].Path, row.Path)
		require.Equal(t, changed[index].Signature, row.Signature)
		require.Equal(t, changed[index].Size, row.Size)
		require.Equal(t, changed[index].Done, row.Done)
		require.Equal(t, changed[index].Detail.GetMode(), row.Detail.GetMode())
	}

	// Another unique column can find the rows, and the model of the statement names the table.
	type half struct {
		Path string
		Done bool
	}
	require.NoError(t, resource.UpdateRows(db.Model(&updatedRow{}), []*half{{Path: "a", Done: true}}, "path", "done"))
	require.NoError(t, db.First(after[0], after[0].ID).Error)
	require.True(t, after[0].Done)
	require.NoError(t, resource.UpdateRows(db, []*updatedRow{}, "id", "done"))
}
