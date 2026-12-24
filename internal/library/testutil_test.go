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
	return resourcetest.OpenCatalog(t)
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
	page, err := l.ListFileRows(context.Background(), parentID, entity.FileScope_FILE_SCOPE_ALL, false, "", "", maxFileSearchLimit)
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
// carried before the statement, one slice per statement.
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
				ids = append(ids, reflect.Indirect(value.Index(index)).FieldByName("ID").Int())
			}
		} else {
			ids = append(ids, value.FieldByName("ID").Int())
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
