package resource

import (
	"iter"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// sqlitePairs bounds the pairs of one SQLite statement. For a longer list SQLite reads the whole index of
// the joined table into a Bloom filter first, once the table has statistics.
const sqlitePairs = 100

// Pairs yields the pairs (ids[i], names[i]) of one owner as sources of rows for the FROM clause of a query, each
// named pairs with the columns owner, id and name. A lookup of many rows by these columns joins them, pairs first:
//
//	SELECT entry.* FROM ? CROSS JOIN entries AS entry
//	WHERE entry.owner_id = pairs.owner AND entry.parent_id = pairs.id AND entry.name = pairs.name
//
// The condition on the owner names its column here, not its value: PostgreSQL expects hardly a row for a value
// that is newer than its statistics, and then reads all rows of the owner for each lookup.
//
// SQLite gets lists of values, and PostgreSQL arrays, whose statement has one text for any number of pairs, so
// that it is prepared once. Every source needs a query of its own.
func Pairs(db *gorm.DB, owner int64, ids []int64, names []string) iter.Seq[clause.Expr] {
	return func(yield func(clause.Expr) bool) {
		if len(ids) == 0 {
			return
		}
		if db.Dialector.Name() == "postgres" {
			// The driver takes a pointer to a slice as one array; GORM would spread the slice itself.
			owners := slices.Repeat([]int64{owner}, len(ids))
			yield(clause.Expr{SQL: "unnest(CAST(? AS bigint[]), CAST(? AS bigint[]), CAST(? AS text[])) AS pairs(owner, id, name)", Vars: []any{&owners, &ids, &names}})
			return
		}
		offset := 0
		for chunk := range slices.Chunk(ids, sqlitePairs) {
			values := append(make([]any, 0, 1+2*len(chunk)), owner)
			for index, id := range chunk {
				values = append(values, id, names[offset+index])
			}
			offset += len(chunk)
			rows := strings.TrimSuffix(strings.Repeat("(?,?),", len(chunk)), ",")
			if !yield(clause.Expr{SQL: "(SELECT ? AS owner, column1 AS id, column2 AS name FROM (VALUES " + rows + ")) AS pairs", Vars: values}) {
				return
			}
		}
	}
}
