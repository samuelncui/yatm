package restore

import (
	"encoding/json"
	"math"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

func TestRestoreNanosecondsRoundTrip(t *testing.T) {
	// Version cutoffs, output metadata and observed copy health retain exact signed nanoseconds.
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "restore.db"))
	require.NoError(t, err)
	raw, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	require.NoError(t, db.AutoMigrate(&File{}, &Copy{}))
	last := int64(math.MaxInt64)
	file := &File{ItemID: 1, Path: "file", LastArchivedAtNS: &last, Selected: &entity.RestoreSelected{MtimeNs: math.MinInt64}}
	copy := &Copy{ID: 1, ItemID: 1, MediaID: 1, PlacementPath: "file",
		HealthDetail: &entity.RestoreCopyHealth{CheckedAtNs: 1780000000000123456}}
	require.NoError(t, db.Create(file).Error)
	require.NoError(t, db.Create(copy).Error)
	var storedFile File
	var storedCopy Copy
	require.NoError(t, db.First(&storedFile, 1).Error)
	require.NoError(t, db.First(&storedCopy, 1).Error)
	require.Equal(t, file.LastArchivedAtNS, storedFile.LastArchivedAtNS)
	require.Equal(t, file.Selected.GetMtimeNs(), storedFile.Selected.GetMtimeNs())
	require.Equal(t, copy.HealthDetail.GetCheckedAtNs(), storedCopy.HealthDetail.GetCheckedAtNs())
	data, err := json.Marshal(&storedFile)
	require.NoError(t, err)
	require.Contains(t, string(data), `"last_archived_at_ns":"9223372036854775807"`)
}
