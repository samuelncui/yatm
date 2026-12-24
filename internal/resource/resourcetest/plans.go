package resourcetest

import (
	"fmt"
	"path"
	"regexp"
	"runtime"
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

// WholeRead allows the statements whose text contains SQL to read all rows of one owner or a whole table, and
// Reason says why they need them.
type WholeRead struct{ SQL, Reason string }

// OwnedTable is a table whose rows belong to owners. Columns are the ones that tell only the owner and the kind
// of row, so a read narrowed by nothing else takes all rows of an owner.
type OwnedTable struct {
	Name    string
	Columns []string
}

// CheckNarrowReads fails t when a statement that the code under test runs through db from now on makes SQLite
// read a whole table of tables, or all rows of one owner. Such a statement gives the right answer in every
// test and only gets slow with the size of a Library, for example when it asks for a column no index holds.
// Statements of test files themselves are left out. On another database it checks nothing.
func CheckNarrowReads(t testing.TB, db *gorm.DB, tables []OwnedTable, excuses ...WholeRead) {
	t.Helper()
	for _, excuse := range excuses {
		require.NotEmpty(t, excuse.SQL)
		require.NotEmpty(t, excuse.Reason)
	}
	if db.Dialector.Name() != "sqlite" {
		return
	}

	// Explain each statement once, as it is about to run or, for a change, right after it ran.
	var seen sync.Map
	check := func(tx *gorm.DB) {
		query := tx.Statement.SQL.String()
		if tx.Error != nil || tx.DryRun || !rowStatement.MatchString(query) || calledByTest() {
			return
		}
		if _, found := seen.LoadOrStore(query, struct{}{}); found {
			return
		}
		if slices.ContainsFunc(excuses, func(excuse WholeRead) bool { return strings.Contains(query, excuse.SQL) }) {
			return
		}
		steps, err := explainQuery(tx, query)
		if err != nil {
			t.Errorf("explain statement failed, %v\n%s", err, query)
			return
		}
		for _, step := range steps {
			if table := wholeRead(query, step, tables); table != "" {
				t.Errorf("statement reads all rows of %s or of one owner in it:\n%s\n%s", table, query, strings.Join(steps, "\n"))
				return
			}
		}
	}
	checkQuery := func(tx *gorm.DB) {
		if tx.Error == nil {
			callbacks.BuildQuerySQL(tx)
			check(tx)
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("resourcetest:narrow_query", checkQuery))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("resourcetest:narrow_row", checkQuery))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("resourcetest:narrow_update", check))
	require.NoError(t, db.Callback().Delete().After("gorm:delete").Register("resourcetest:narrow_delete", check))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("resourcetest:narrow_raw", check))
}

// calledByTest reports whether the statement being checked was written in a test or in a package for tests.
func calledByTest() bool {
	callers := make([]uintptr, 32)
	frames := runtime.CallersFrames(callers[:runtime.Callers(1, callers)])
	for {
		// The first frame that is neither this file nor GORM wrote the statement.
		frame, more := frames.Next()
		if !strings.HasSuffix(frame.File, "/resourcetest/plans.go") && !strings.Contains(frame.File, "/gorm.io/") {
			directory, name := path.Split(frame.File)
			return strings.HasSuffix(name, "_test.go") || strings.HasSuffix(directory, "test/")
		}
		if !more {
			return false
		}
	}
}

var (
	rowStatement   = regexp.MustCompile(`(?i)^\s*(SELECT|WITH|UPDATE|DELETE|INSERT INTO \S+ \([^)]*\) SELECT)\b`)
	planStep       = regexp.MustCompile(`^(SCAN|SEARCH) (\w+)(?:.*? \((.*)\))?`)
	planConstraint = regexp.MustCompile(`\w+`)
)

// wholeRead returns the table of tables that a plan step of query reads whole or by its owner alone, or "".
func wholeRead(query, step string, tables []OwnedTable) string {
	parts := planStep.FindStringSubmatch(step)
	if parts == nil {
		return ""
	}
	for _, table := range tables {
		// A step names the alias a query gave the table.
		alias := regexp.MustCompile(`(?i)\b` + table.Name + "[\"`]? (?:AS )?[\"`]?" + parts[2] + `\b`)
		if parts[2] != table.Name && !alias.MatchString(query) {
			continue
		}
		columns := planConstraint.FindAllString(parts[3], -1)
		if parts[1] == "SCAN" || !slices.ContainsFunc(columns, func(column string) bool {
			return column != "AND" && !slices.Contains(table.Columns, column)
		}) {
			return table.Name
		}
	}
	return ""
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
		// Rows are read after the callback, so the statement is built and explained before it.
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("resourcetest:plan_row", func(tx *gorm.DB) {
			if tx.Error == nil {
				callbacks.BuildQuerySQL(tx)
				record(tx)
			}
		}))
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
