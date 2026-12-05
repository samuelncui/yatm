//go:build !cgo

package resource

import (
	"errors"

	"modernc.org/sqlite"
)

// The driver turns on extended result codes for every connection.
func sqliteUniqueViolation(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code() == sqliteConstraintUnique
}
