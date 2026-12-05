package resource

import (
	"errors"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const (
	mysqlDuplicateKey      = 1062
	sqliteConstraintUnique = 2067
)

// UniqueViolation reports whether err is a write a unique index rejected because another row holds
// the value: MySQL error 1062, or SQLite's extended code SQLITE_CONSTRAINT_UNIQUE.
func UniqueViolation(err error) bool {
	var mysqlErr *mysqldriver.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == mysqlDuplicateKey
	}
	return sqliteUniqueViolation(err)
}
