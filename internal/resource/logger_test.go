package resource

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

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
	require.Contains(t, logged.String(), "logger_test.go:", "the statement names its call site")
}
