package resource

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJobDatabaseCommitsWithoutWaitingForTheDisk(t *testing.T) {
	db, err := OpenJobSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	defer CloseDB(db)
	pool, err := db.DB()
	require.NoError(t, err)

	// A replaced connection has the same settings.
	for range 2 {
		conn, err := pool.Conn(context.Background())
		require.NoError(t, err)
		var mode string
		var synchronous, busy int
		require.NoError(t, conn.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode))
		require.NoError(t, conn.QueryRowContext(context.Background(), "PRAGMA synchronous").Scan(&synchronous))
		require.NoError(t, conn.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&busy))
		require.Equal(t, "wal", mode)
		require.Equal(t, 1, synchronous, "NORMAL")
		require.Equal(t, 5000, busy)
		require.NoError(t, conn.Close())
		pool.SetMaxIdleConns(0)
	}
}
