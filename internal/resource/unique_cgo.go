//go:build cgo

package resource

import (
	"errors"

	"github.com/mattn/go-sqlite3"
)

func sqliteUniqueViolation(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && int(sqliteErr.ExtendedCode) == sqliteConstraintUnique
}
