package resourcetest

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
)

// SortExcuse allows the paged reads whose SQLite plan has a step containing Plan to sort, and Reason
// says why that sort stays small. A step names its table and index, so a read that takes another index
// is not excused.
type SortExcuse struct{ Plan, Reason string }

var limitClause = regexp.MustCompile(`(?i)\bLIMIT\b`)

// CheckPagedReads fails t when SQLite sorts a query with a LIMIT, run through db from now on, in a
// temporary B-tree: every page of such a read sorts all the rows that are left. Each statement is
// explained before it runs. On another database it checks nothing.
func CheckPagedReads(t testing.TB, db *gorm.DB, excuses ...SortExcuse) {
	t.Helper()
	for _, excuse := range excuses {
		require.NotEmpty(t, excuse.Plan)
		require.NotEmpty(t, excuse.Reason)
	}
	if db.Dialector.Name() != "sqlite" {
		return
	}

	// Build the statement as GORM is about to, then explain it once.
	var seen sync.Map
	check := func(tx *gorm.DB) {
		if tx.Error != nil {
			return
		}
		callbacks.BuildQuerySQL(tx)
		query := tx.Statement.SQL.String()
		if !limitClause.MatchString(query) {
			return
		}
		if _, found := seen.LoadOrStore(query, struct{}{}); found {
			return
		}

		steps, err := explainQuery(tx, query)
		if err != nil {
			t.Errorf("explain paged read failed, %v\n%s", err, query)
			return
		}
		sorts := slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, "USE TEMP B-TREE") })
		excused := slices.ContainsFunc(excuses, func(excuse SortExcuse) bool {
			return slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, excuse.Plan) })
		})
		if sorts && !excused {
			t.Errorf("paged read sorts in a temporary B-tree:\n%s\n%s", query, strings.Join(steps, "\n"))
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("resourcetest:paged_query", check))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("resourcetest:paged_row", check))
}

// RecordPlans explains every query and update run through db from now on, for a lookup that must take
// one index and is not a paged read. The returned function gives the plans recorded since its last
// call, the steps of one statement joined by a newline. On another database it records nothing.
func RecordPlans(t testing.TB, db *gorm.DB) func() []string {
	t.Helper()
	var lock sync.Mutex
	var plans []string
	if db.Dialector.Name() == "sqlite" {
		record := func(tx *gorm.DB) {
			query := tx.Statement.SQL.String()
			if tx.Error != nil || query == "" {
				return
			}
			steps, err := explainQuery(tx, query)
			if err != nil {
				t.Errorf("explain statement failed, %v\n%s", err, query)
				return
			}
			lock.Lock()
			defer lock.Unlock()
			plans = append(plans, strings.Join(steps, "\n"))
		}
		require.NoError(t, db.Callback().Query().After("gorm:query").Register("resourcetest:plan_query", record))
		require.NoError(t, db.Callback().Update().After("gorm:update").Register("resourcetest:plan_update", record))
	}

	return func() []string {
		lock.Lock()
		defer lock.Unlock()
		taken := plans
		plans = nil
		return taken
	}
}

// explainQuery returns the steps of the plan SQLite has for query with the statement's values.
func explainQuery(tx *gorm.DB, query string) ([]string, error) {
	rows, err := tx.Statement.ConnPool.QueryContext(tx.Statement.Context, "EXPLAIN QUERY PLAN "+query, tx.Statement.Vars...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var steps []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			return nil, fmt.Errorf("read query plan step failed, %w", err)
		}
		steps = append(steps, step)
	}
	return steps, rows.Err()
}
