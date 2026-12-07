package resource

import (
	"context"
	"errors"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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

// ExpectUniqueViolation returns a session of db for a write whose caller resolves a unique index
// rejection instead of failing: the session does not log that rejection, which would otherwise be
// reported as an error with the whole statement. Every other error is logged as before.
func ExpectUniqueViolation(db *gorm.DB) *gorm.DB {
	return db.Session(&gorm.Session{Logger: uniqueViolationSilencer{db.Logger}})
}

// uniqueViolationSilencer drops the trace of a statement a unique index rejected.
type uniqueViolationSilencer struct{ logger.Interface }

func (l uniqueViolationSilencer) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if UniqueViolation(err) {
		return
	}
	l.Interface.Trace(ctx, begin, fc, err)
}
