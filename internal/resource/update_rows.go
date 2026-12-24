package resource

import (
	"fmt"
	"reflect"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// updateBatch bounds the rows of one statement, and with it the bound values.
const updateBatch = 256

// UpdateRows gives stored rows of db's model, or else of T, their own values of the named columns, a batch of rows in
// one statement. The unique column key finds the stored row of each, and a row without one is left out; hooks do not
// run. It is for Job databases, which are SQLite: an upsert there binds every column and rewrites the indexes of all
// of them, which takes three times as long.
func UpdateRows[T any](db *gorm.DB, rows []*T, key string, columns ...string) error {
	if len(rows) == 0 {
		return nil
	}
	source := &gorm.Statement{DB: db}
	if err := source.Parse(rows[0]); err != nil {
		return fmt.Errorf("read the columns to update failed, %w", err)
	}
	if db.Statement.Model == nil {
		db = db.Model(new(T))
	}
	db = db.Session(&gorm.Session{})
	changes := make(map[string]any, len(columns))
	for index, column := range columns {
		changes[column] = clause.Column{Table: "changed", Name: fmt.Sprintf("column%d", index+2)}
	}
	for chunk := range slices.Chunk(rows, updateBatch) {
		changed := make(changedRows, 0, len(chunk))
		for _, row := range chunk {
			values := make([]any, 0, 1+len(columns))
			for _, column := range append([]string{key}, columns...) {
				value, _ := source.Schema.FieldsByDBName[column].ValueOf(db.Statement.Context, reflect.ValueOf(row).Elem())
				values = append(values, value)
			}
			changed = append(changed, values)
		}
		if err := db.Clauses(changed, clause.Where{Exprs: []clause.Expression{clause.Eq{
			Column: clause.Column{Table: clause.CurrentTable, Name: key}, Value: clause.Column{Table: "changed", Name: "column1"},
		}}}).UpdateColumns(changes).Error; err != nil {
			return err
		}
	}
	return nil
}

// changedRows is the FROM clause of an update that takes its values from a list of rows.
type changedRows [][]any

func (changedRows) Name() string { return "FROM" }

func (r changedRows) MergeClause(from *clause.Clause) { from.Expression = r }

func (r changedRows) Build(builder clause.Builder) {
	_, _ = builder.WriteString("(VALUES ")
	for index, values := range r {
		if index > 0 {
			_ = builder.WriteByte(',')
		}
		_ = builder.WriteByte('(')
		builder.AddVar(builder, values...)
		_ = builder.WriteByte(')')
	}
	_, _ = builder.WriteString(") AS changed")
}
