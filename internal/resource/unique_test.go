package resource

import (
	"bytes"
	"fmt"
	"log"
	"path/filepath"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/logger"
)

func TestUniqueViolationRecognizesOnlyDuplicateKeys(t *testing.T) {
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, CloseDB(db)) })
	require.NoError(t, db.Exec("CREATE TABLE entries (parent INTEGER, name TEXT, note TEXT NOT NULL)").Error)
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_entries ON entries (parent, name)").Error)
	require.NoError(t, db.Exec("INSERT INTO entries VALUES (1, 'a', '')").Error)

	// A duplicate is recognized even when wrapped; other constraint and statement errors are not.
	duplicate := db.Exec("INSERT INTO entries VALUES (1, 'a', '')").Error
	require.True(t, UniqueViolation(duplicate))
	require.True(t, UniqueViolation(fmt.Errorf("create entry, %w", duplicate)))
	require.False(t, UniqueViolation(db.Exec("INSERT INTO entries VALUES (1, 'b', NULL)").Error))
	require.False(t, UniqueViolation(db.Exec("INSERT INTO missing VALUES (1)").Error))
	require.False(t, UniqueViolation(nil))
	require.True(t, UniqueViolation(&mysqldriver.MySQLError{Number: mysqlDuplicateKey}))
	require.False(t, UniqueViolation(&mysqldriver.MySQLError{Number: mysqlDeadlock}))
}

func TestExpectUniqueViolationLogsOnlyOtherErrors(t *testing.T) {
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, CloseDB(db)) })
	require.NoError(t, db.Exec("CREATE TABLE entries (parent INTEGER, name TEXT, note TEXT NOT NULL)").Error)
	require.NoError(t, db.Exec("CREATE UNIQUE INDEX idx_entries ON entries (parent, name)").Error)
	require.NoError(t, db.Exec("INSERT INTO entries VALUES (1, 'a', '')").Error)
	var logged bytes.Buffer
	db.Logger = logger.New(log.New(&logged, "", 0), logger.Config{LogLevel: logger.Error})
	expecting := ExpectUniqueViolation(db)

	// The duplicate reaches the caller and writes nothing to the logger.
	require.True(t, UniqueViolation(expecting.Exec("INSERT INTO entries VALUES (1, 'a', '')").Error))
	require.Empty(t, logged.String())

	// Another failure of the same session is logged, and so is a duplicate outside it.
	require.Error(t, expecting.Exec("INSERT INTO entries VALUES (1, 'b', NULL)").Error)
	require.Contains(t, logged.String(), "INSERT INTO entries VALUES (1, 'b', NULL)")
	logged.Reset()
	require.True(t, UniqueViolation(db.Exec("INSERT INTO entries VALUES (1, 'a', '')").Error))
	require.Contains(t, logged.String(), "INSERT INTO entries VALUES (1, 'a', '')")
}
