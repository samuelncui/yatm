package restore

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

func TestRestoreSchemaCreatesOnlyPlannedTables(t *testing.T) {
	// Create the complete Restore bundle schema, including durable output reservations.
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&executor.JobRecord{}))
	require.NoError(t, db.AutoMigrate(&Config{}, &Media{}, &Copy{}, &File{}))

	// Execution tables stay kind-specific and do not leak into the shared catalog.
	var tables []string
	require.NoError(t, db.Raw(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name",
	).Scan(&tables).Error)
	require.Equal(t, []string{"config", "copies", "files", "job", "media"}, tables)

	// Each table keeps its entry, the columns SQL uses and one blob per whole that is read together.
	columnsOf := func(table string) []string {
		var columns []string
		require.NoError(t, db.Raw("SELECT name FROM pragma_table_info('"+table+"') ORDER BY cid").Scan(&columns).Error)
		return columns
	}
	require.Equal(t, []string{
		"id", "item_id", "media_id", "status", "rebuild", "held", "failed", "placement_order", "placement_path", "placement_detail", "health_pending", "health_detail",
	}, columnsOf("copies"))
	require.Equal(t, []string{"id", "identity", "profile"}, columnsOf("media"))
	require.Equal(t, []string{
		"item_id", "path", "file_id", "size", "last_archived_at_ns", "selected", "rebuild", "output_stage", "output_read_media_id",
		"result_completed", "result_damaged", "result_linked", "result_failed", "result_detail",
	}, columnsOf("files"))
	require.True(t, db.Migrator().HasIndex(&Copy{}, "idx_copies_media_status_order"))

	// The placement is one nullable protobuf blob without another table or order index.
	var locator struct {
		Type    string
		NotNull int
	}
	require.NoError(t, db.Raw(`SELECT type, "notnull" AS not_null FROM pragma_table_info('copies') WHERE name = 'placement_detail'`).Scan(&locator).Error)
	require.Equal(t, "blob", strings.ToLower(locator.Type))
	require.Zero(t, locator.NotNull)
}
