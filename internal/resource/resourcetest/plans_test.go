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
