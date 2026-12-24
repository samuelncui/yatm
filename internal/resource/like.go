package resource

import (
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LikeEscape makes the next character of a Like pattern stand for itself.
const LikeEscape = '!'

// Like is the condition that a column matches a LIKE pattern, which ignores the case of ASCII letters on
// both databases. SQLite's LIKE does so by itself, and lowering every value first would take as long as the
// match again. PostgreSQL's compares them, and lowering takes less time than its ILIKE.
type Like struct {
	// Column is a name the code owns.
	Column, Pattern string
}

func (l Like) Build(builder clause.Builder) {
	open, end := "", ""
	if statement, ok := builder.(*gorm.Statement); ok && statement.Dialector.Name() == "postgres" {
		open, end = "LOWER(", ")"
	}
	_, _ = builder.WriteString(open + l.Column + end + " LIKE " + open)
	builder.AddVar(builder, l.Pattern)
	_, _ = builder.WriteString(end + " ESCAPE '" + string(LikeEscape) + "'")
}
