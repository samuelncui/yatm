// Package librarytest checks what every test that writes to a Library may ask of its tables.
package librarytest

import (
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type pathTreeRow struct {
	ID, Owner, ParentID int64
	Name, Path          string
	IsDir               bool
	Signature           []byte
	Size, MtimeNS       int64
	Mode                uint32
}

// RequirePathTrees checks that every Position and every original stands where its path says: its parent_id is
// the row of the directory above it on the same Media or Location, and its path that directory's path with its
// name. A directory has something below it and holds no facts of its own.
func RequirePathTrees(t testing.TB, db *gorm.DB) {
	t.Helper()
	RequirePathTree(t, db, "positions", "media_id")
	RequirePathTree(t, db, "file_locations", "location_id")

	// The original of a File has it, and a directory has none.
	var mismatched int64
	require.NoError(t, db.Table("file_locations").Where("is_dir = (file_id IS NOT NULL)").Count(&mismatched).Error)
	require.Zero(t, mismatched, "file_locations: the wrong rows have a file_id")
}

// RequirePathTree is RequirePathTrees for one table, whose column owner names the Media or the Location.
func RequirePathTree(t testing.TB, db *gorm.DB, table, owner string) {
	t.Helper()
	var rows []*pathTreeRow
	require.NoError(t, db.Table(table).Select("id, "+owner+" AS owner, parent_id, name, path, is_dir, signature, "+
		"COALESCE(size, 0) AS size, COALESCE(mtime_ns, 0) AS mtime_ns, COALESCE(mode, 0) AS mode").Order("id").Scan(&rows).Error)
	byID := make(map[int64]*pathTreeRow, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}

	occupied := make(map[int64]bool)
	for _, row := range rows {
		directory := &pathTreeRow{Owner: row.Owner, IsDir: true}
		if row.ParentID != 0 {
			directory = byID[row.ParentID]
			require.NotNil(t, directory, "%s: %q has no directory row %d", table, row.Path, row.ParentID)
		}
		require.True(t, directory.IsDir, "%s: %q stands below the file %q", table, row.Path, directory.Path)
		require.Equal(t, directory.Owner, row.Owner, "%s: %q stands below a directory of another owner", table, row.Path)
		occupied[row.ParentID] = true

		path := directory.Path + row.Name
		if row.IsDir {
			path += "/"
		}
		require.Equal(t, path, row.Path, "%s: row %d", table, row.ID)
	}
	for _, row := range rows {
		if !row.IsDir {
			continue
		}
		require.True(t, occupied[row.ID], "%s: nothing is below the directory %q", table, row.Path)
		require.Equal(t, uint32(fs.ModeDir), row.Mode, "%s: %q", table, row.Path)
		require.Empty(t, row.Signature, "%s: %q", table, row.Path)
		require.Zero(t, row.Size, "%s: %q", table, row.Path)
		require.Zero(t, row.MtimeNS, "%s: %q", table, row.Path)
	}
}
