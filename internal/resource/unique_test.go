package resource

import (
	"bytes"
	"fmt"
	"log"
	"path/filepath"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

func TestMissingRowsAreNotLogged(t *testing.T) {
	// A connection opens with logger.Default, which the package sets to catalogLogger.
	var logged bytes.Buffer
	saved := logger.Default
	logger.Default = catalogLogger(&logged)
	t.Cleanup(func() { logger.Default = saved })
	db, err := OpenSQLite(filepath.Join(t.TempDir(), "catalog.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, CloseDB(db)) })
	require.NoError(t, db.Exec("CREATE TABLE entries (id INTEGER PRIMARY KEY)").Error)

	// A missing row reaches the caller and writes nothing to the logger; a failing statement is logged.
	var entry struct{ ID int64 }
	require.ErrorIs(t, db.Table("entries").First(&entry).Error, gorm.ErrRecordNotFound)
	require.Empty(t, logged.String())
	require.Error(t, db.Exec("SELECT * FROM missing").Error)
	require.Contains(t, logged.String(), "SELECT * FROM missing")
	require.Contains(t, logged.String(), "unique_test.go:", "the statement names its call site")
}
