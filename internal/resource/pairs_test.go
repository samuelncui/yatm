package resource_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

type pairedRow struct {
	ID       int64
	OwnerID  int64  `gorm:"uniqueIndex:idx_paired_rows_name,priority:1"`
	ParentID int64  `gorm:"uniqueIndex:idx_paired_rows_name,priority:2"`
	Name     string `gorm:"type:varchar(255);uniqueIndex:idx_paired_rows_name,priority:3"`
}

func TestPairsJoinEveryAskedRowThroughTheIndex(t *testing.T) {
	db := resourcetest.OpenCatalog(t)
	require.NoError(t, db.AutoMigrate(&pairedRow{}))

	// Every name stands below several parents, and some hold characters that SQL or an array would quote.
	names := []string{"a", "A", "照片", `quote"d`, `back\slash`, "brace{,}", "it's", "NULL", " "}
	for index := range 300 {
		names = append(names, fmt.Sprintf("file-%03d", index))
	}
	// The rows of the second owner come after the statistics, which know nothing of it.
	for owner := int64(1); owner <= 2; owner++ {
		var rows []*pairedRow
		for parent := int64(1); parent <= 3; parent++ {
			for _, name := range names {
				rows = append(rows, &pairedRow{OwnerID: owner, ParentID: parent, Name: name})
			}
		}
		require.NoError(t, db.CreateInBatches(rows, 500).Error)
		if owner == 1 {
			require.NoError(t, db.Exec("ANALYZE").Error)
		}
	}

	// Ask for each name below the second parent, and for one below a parent that has no rows.
	ids, asked := []int64{7}, []string{"a"}
	for _, name := range names {
		ids, asked = append(ids, 2), append(asked, name)
	}
	plans := resourcetest.RecordPlans(t, db)
	var found []string
	for source := range resource.Pairs(db, 2, ids, asked) {
		var page []*pairedRow
		require.NoError(t, db.Raw("SELECT entry.* FROM ? CROSS JOIN paired_rows AS entry "+
			"WHERE entry.owner_id = pairs.owner AND entry.parent_id = pairs.id AND entry.name = pairs.name", source).Find(&page).Error)
		for _, row := range page {
			require.EqualValues(t, 2, row.OwnerID)
			require.EqualValues(t, 2, row.ParentID)
			found = append(found, row.Name)
		}
	}
	require.ElementsMatch(t, names, found)
	for _, plan := range plans() {
		require.Contains(t, plan, "SEARCH entry USING")
		require.NotContains(t, plan, "BLOOM")
	}

	// No pairs need no statement.
	for range resource.Pairs(db, 2, nil, nil) {
		require.Fail(t, "a source without rows")
	}
}

func TestPairsOfANewOwnerAreLookedUpByTheWholeIndex(t *testing.T) {
	db := resourcetest.OpenCatalog(t)
	if db.Dialector.Name() != "postgres" {
		t.Skip("SQLite looks pairs up in the order of the query, whatever its statistics say")
	}
	require.NoError(t, db.AutoMigrate(&pairedRow{}))

	// The statistics know a large owner and nothing of the one that comes after them.
	fill := "INSERT INTO paired_rows (owner_id, parent_id, name) SELECT ?, n % 100, 'file-' || n FROM generate_series(1, ?) AS n"
	require.NoError(t, db.Exec(fill, 1, 100_000).Error)
	require.NoError(t, db.Exec("ANALYZE").Error)
	require.NoError(t, db.Exec(fill, 2, 5_000).Error)

	for source := range resource.Pairs(db, 2, []int64{1, 2, 3}, []string{"file-1", "file-2", "file-3"}) {
		var plan []string
		require.NoError(t, db.Raw("EXPLAIN SELECT entry.* FROM ? CROSS JOIN paired_rows AS entry "+
			"WHERE entry.owner_id = pairs.owner AND entry.parent_id = pairs.id AND entry.name = pairs.name", source).Scan(&plan).Error)
		require.Regexp(t, `Index Cond: \(\(owner_id = pairs.owner\) AND \(parent_id = pairs.id\) AND`, strings.Join(plan, "\n"))
	}
}
