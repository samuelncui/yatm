package resourcetest

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

type planRow struct {
	ID    int64
	Owner int64 `gorm:"index"`
	Name  string
}

// failures records what a check reports instead of failing the test.
type failures struct {
	testing.TB
	messages []string
}

func (f *failures) Errorf(format string, args ...any) {
	f.messages = append(f.messages, fmt.Sprintf(format, args...))
}

func TestCheckPagedReadsReportsSortedPages(t *testing.T) {
	for name, test := range map[string]struct {
		order   string
		limit   int
		excuses []SortExcuse
		reports int
	}{
		"page in index order":   {order: "id", limit: 1},
		"sorted whole read":     {order: "name", limit: -1},
		"sorted page":           {order: "name", limit: 1, reports: 1},
		"excused sorted page":   {order: "name", limit: 1, excuses: []SortExcuse{{Plan: "(owner=?)", Reason: "one owner"}}},
		"excuse of other index": {order: "name", limit: 1, excuses: []SortExcuse{{Plan: "(name=?)", Reason: "one name"}}, reports: 1},
	} {
		t.Run(name, func(t *testing.T) {
			db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "plans.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = resource.CloseDB(db) })
			require.NoError(t, db.AutoMigrate(&planRow{}))
			recorded := &failures{TB: t}
			CheckPagedReads(recorded, db, test.excuses...)

			// A statement is reported once, whether GORM reads it as rows or into values.
			for range 2 {
				var rows []planRow
				require.NoError(t, db.Where("owner = ?", 1).Order(test.order).Limit(test.limit).Find(&rows).Error)
				iterator, err := db.Model(&planRow{}).Where("owner = ?", 1).Order(test.order).Limit(test.limit).Rows()
				require.NoError(t, err)
				require.NoError(t, iterator.Close())
			}
			require.Len(t, recorded.messages, test.reports)
		})
	}
}

func TestWholeReadTellsReadsThatNothingNarrows(t *testing.T) {
	tables := []OwnedTable{{Name: "plan_rows", Columns: []string{"owner", "is_dir"}}}
	for step, expected := range map[string]string{
		"SCAN plan_rows": "plan_rows",
		"SCAN entry":     "plan_rows",
		"SCAN plan_rows USING COVERING INDEX idx_name":                               "plan_rows",
		"SEARCH plan_rows USING INDEX idx_owner (owner=?)":                           "plan_rows",
		"SEARCH entry USING COVERING INDEX idx_state (owner=? AND is_dir=?)":         "plan_rows",
		"SEARCH entry USING INDEX idx_name (owner=? AND parent_id=? AND name=?)":     "",
		"SEARCH plan_rows USING INDEX idx_name (owner=? AND (parent_id,name)>(?,?))": "",
		"SEARCH plan_rows USING INTEGER PRIMARY KEY (rowid=?)":                       "",
		"SCAN pairs":                   "",
		"SCAN others":                  "",
		"USE TEMP B-TREE FOR ORDER BY": "",
	} {
		require.Equal(t, expected, wholeRead("SELECT * FROM pairs CROSS JOIN plan_rows AS entry", step, tables), step)
	}

	// An insert that selects its rows reads as well.
	require.True(t, rowStatement.MatchString("INSERT INTO plan_rows (id, name) SELECT id, name FROM others"))
	require.False(t, rowStatement.MatchString("INSERT INTO `plan_rows` (`id`) VALUES (?)"))
}
