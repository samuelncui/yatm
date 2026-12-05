package resource

import (
	"fmt"
	"path/filepath"
	"testing"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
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
