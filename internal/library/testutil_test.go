package library

import (
	"context"
	"reflect"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openTestLibraryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := resourcetest.OpenCatalog(t)
	resourcetest.CheckNarrowReads(t, db, []resourcetest.OwnedTable{{Name: "positions", Columns: []string{"media_id", "is_dir"}},
		{Name: "file_locations", Columns: []string{"location_id", "is_dir"}}}, wholeTreeReads...)
	return db
}

// wholeTreeReads are the statements that need every row of a Media or a Location. Every test Library reports any other one,
// which asks for something that no index holds, such as a whole path.
var wholeTreeReads = []resourcetest.WholeRead{
	{SQL: "COUNT(*) AS file_count", Reason: "the number and the newest time of a Media's copies cover them all"},
	{SQL: "SELECT COALESCE(MAX(written_at_ns), 0) FROM `positions`", Reason: "the last write of a series member is the newest of its copies"},
	{SQL: "COALESCE(SUM(COALESCE(stored_size, size)), 0)", Reason: "a Media's written bytes add up all of its copies"},
	{SQL: "SELECT COUNT(*) AS files, COALESCE(SUM(size), 0) AS size FROM `positions`", Reason: "the progress of a Scan is measured against all copies of the Media"},
	{SQL: "SELECT `signature` FROM `positions` WHERE media_id = ? AND is_dir = ?", Reason: "a changed Media covers originals with all of its copies"},
	{SQL: "SELECT `id` FROM `positions` WHERE media_id = ? AND is_dir = ?", Reason: "work on every copy of a Media lists them once"},
	{SQL: "SELECT `path` FROM `positions` WHERE media_id = ? AND is_dir = ?", Reason: "a Scan is checked against every path of its Media"},
	{SQL: "SELECT signature, file_id FROM `file_locations` WHERE location_id IN", Reason: "identical files are found among all signatures of the selected Locations"},
	{SQL: "SELECT count(*) FROM `positions` WHERE media_id IN", Reason: "the dry run of a Media deletion counts all of its rows"},
	{SQL: "EXISTS (SELECT 1 FROM positions WHERE positions.media_id = media.id)", Reason: "it stops at the first copy of each Media"},
	{SQL: "LEFT JOIN media ON media.id = positions.media_id", Reason: "an import checks the reference of every copy"},
	{SQL: "LEFT JOIN files ON files.id = file_locations.file_id LEFT JOIN locations", Reason: "an import checks the references of every original"},
	{SQL: "WHERE (files.kind = ? AND file_locations.signature IS NOT NULL) AND (EXISTS", Reason: "an import covers every original"},
	{SQL: "UNION ALL SELECT signature, file_id FROM file_versions", Reason: "identical files are found among all signatures of the Library"},
	{SQL: "o ON o.file_id = files.id WHERE 1 = 0", Reason: "the columns of a live query are named after tables it reads no row of"},
	{SQL: "SELECT count(*) FROM `file_locations` WHERE location_id = ? AND is_dir = ?", Reason: "the dry run of a Location deletion counts all of its originals"},
	{SQL: "SELECT * FROM `positions` LIMIT 1", Reason: "the schema migration reads the names of the columns"},
	{SQL: "SELECT * FROM `file_locations` LIMIT 1", Reason: "the schema migration reads the names of the columns"},
	{SQL: "NOT EXISTS (SELECT 1 FROM `media` WHERE media.id = positions.media_id)", Reason: "Trim looks for copies whose Media is gone"},
}

func newTestLibrary(t *testing.T) (*gorm.DB, *Library) {
	t.Helper()
	db := openTestLibraryDB(t)
	lib := New(db)
	require.NoError(t, lib.PrepareTemporary(t.TempDir()))
	require.NoError(t, lib.AutoMigrate())
	return db, lib
}

// newTestLibraryWithSettings also returns the Settings module the Library reads its group from.
func newTestLibraryWithSettings(t *testing.T) (*gorm.DB, *Library, *settingspkg.Module) {
	t.Helper()
	db := openTestLibraryDB(t)
	settings := settingspkg.New(db, settingspkg.PreviewDefinition{})
	lib := NewWithSettings(db, settings.LibraryReader)
	require.NoError(t, lib.PrepareTemporary(t.TempDir()))
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	return db, lib, settings
}

// listTestChildren reads one complete directory level through the Files listing.
func listTestChildren(t testing.TB, l *Library, parentID int64) []*File {
	t.Helper()
	page, err := l.ListFileRows(context.Background(), parentID, entity.FileScope_FILE_SCOPE_ALL, false, "", "", entity.MaxFileSearchLimit)
	require.NoError(t, err)
	require.Empty(t, page.NextCursor)
	return page.Files
}

func readTestPosition(l *Library, id int64) (*Position, error) {
	position := new(Position)
	if err := l.db.First(position, id).Error; err != nil {
		return nil, err
	}
	return position, nil
}

// saveTestOriginal records the original of a File again, with the path and facts it has now.
func saveTestOriginal(t testing.TB, db *gorm.DB, original *FileLocation) {
	t.Helper()
	stored := new(FileLocation)
	require.NoError(t, db.Where("file_id = ?", original.FileID).Take(stored).Error)
	require.NoError(t, deleteOriginals(db, []*FileLocation{stored}))
	original.ID, original.ParentID, original.Name = 0, 0, ""
	require.NoError(t, db.Create(original).Error)
}

func createFileRows(t testing.TB, db *gorm.DB, files ...*File) {
	t.Helper()
	for _, file := range files {
		require.NoError(t, createFileRow(db, file))
	}
	// A fixture may give its own IDs; rows created later must not take them.
	require.NoError(t, resource.ContinueSequences(db, sequencedTables...))
}

func mergeFiles(ctx context.Context, lib *Library, targetID int64, sourceIDs ...int64) error {
	_, err := lib.MergeFileMembers(ctx, targetID, func(yield func([]int64) error) error { return yield(sourceIDs) }, false)
	return err
}

// trashFiles runs the shared logical Remove operation for the selected Files.
func trashFiles(ctx context.Context, lib *Library, ids ...int64) error {
	refs := make([]string, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, strconv.FormatInt(id, 10))
	}
	_, err := lib.organizeTree(ctx, treeops.Request{Kind: treeops.Delete, Sources: refs})
	return err
}

// deadlockOnce makes the first insert into table fail like a PostgreSQL deadlock after it ran, so the
// enclosing write transaction rolls back and runs again. It returns the IDs each insert's rows
// carried before the statement, one slice per statement; a table without an ID column records none.
func deadlockOnce(t *testing.T, db *gorm.DB, table string) *[][]int64 {
	t.Helper()
	var seen [][]int64
	before, after := "test:deadlock-before-"+table, "test:deadlock-after-"+table
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(before, func(tx *gorm.DB) {
		if tx.Statement.Table != table {
			return
		}
		var ids []int64
		value := reflect.Indirect(tx.Statement.ReflectValue)
		if value.Kind() == reflect.Slice {
			for index := range value.Len() {
				if id := reflect.Indirect(value.Index(index)).FieldByName("ID"); id.IsValid() {
					ids = append(ids, id.Int())
				}
			}
		} else if id := value.FieldByName("ID"); id.IsValid() {
			ids = append(ids, id.Int())
		}
		seen = append(seen, ids)
	}))
	require.NoError(t, db.Callback().Create().After("gorm:create").Register(after, func(tx *gorm.DB) {
		if tx.Statement.Table == table && len(seen) == 1 {
			tx.AddError(&pgconn.PgError{Code: "40P01", Message: "injected deadlock"})
		}
	}))
	t.Cleanup(func() {
		_ = db.Callback().Create().Remove(before)
		_ = db.Callback().Create().Remove(after)
	})
	return &seen
}
