package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestPublishFileOperationRepeatAfterPartialFailureConverges stops a primitive's publication. A removal stops in
// its second batch of originals, and the first one stays published; a move is one transaction and publishes
// nothing. Publishing the same operation again moves or retires the originals still below the source, ending
// with one run's Catalog.
func TestPublishFileOperationRepeatAfterPartialFailureConverges(t *testing.T) {
	for _, test := range []struct {
		kind   entity.FileOperationKind
		target string
		// fail selects the statement on originals that stops the publication.
		fail func(statement string, deletes int64) bool
		// published counts the originals the stopped publication settled.
		published int
	}{
		{entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, "moved",
			func(statement string, _ int64) bool { return statement == "update" }, 0},
		// Each batch retires its originals with one statement.
		{entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, ".trash/batch/dir",
			func(statement string, deletes int64) bool { return statement == "delete" && deletes == 2 }, publicationBatch},
	} {
		t.Run(test.kind.String(), func(t *testing.T) {
			want := fileOperationScenario(t, test.kind, test.target, nil, 0)
			got := fileOperationScenario(t, test.kind, test.target, test.fail, test.published)
			require.Equal(t, want, got)
		})
	}
}

func countPrefix(originals map[string]int64, prefix string) int {
	count := 0
	for name := range originals {
		if strings.HasPrefix(name, prefix) {
			count++
		}
	}
	return count
}

// fileOperationScenario publishes one primitive over 2,300 originals below dir/, next to an
// unrelated dirx/ original, a stale association at one target path and an untouched neighbour at
// another; with fail set, the first attempt stops and a second one repeats it.
func fileOperationScenario(t *testing.T, kind entity.FileOperationKind, target string,
	fail func(string, int64) bool, published int) []string {
	t.Helper()
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	var entries []*ObservedEntry
	for i := 0; i < 2300; i++ {
		entry := observedTestEntry(fmt.Sprintf("dir/%05d", i), fmt.Sprint(i))
		entry.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "fs", KeyValue: []byte(fmt.Sprint(i))}}
		entries = append(entries, entry)
	}
	entries = append(entries, observedTestEntry("dirx/kept", "outside"), observedTestEntry("moved/00005", "stale"),
		observedTestEntry("moved/neighbour", "neighbour"))
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(entries...), nil, nil)
	require.NoError(t, err)

	operation := &FileOperation{LocationID: location.ID, Kind: kind, SourcePath: "dir", TargetPath: target}
	if fail != nil {
		var armed atomic.Bool
		var deletes atomic.Int64
		injected := errors.New("injected publication failure")
		check := func(statement string) func(*gorm.DB) {
			return func(tx *gorm.DB) {
				if !armed.Load() || tx.Statement.Table != "file_locations" {
					return
				}
				count := int64(0)
				if statement == "delete" {
					count = deletes.Add(1)
				}
				if fail(statement, count) {
					tx.AddError(injected)
				}
			}
		}
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-update", check("update")))
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:fail-delete", check("delete")))
		armed.Store(true)
		require.ErrorIs(t, lib.PublishFileOperation(ctx, operation), injected)
		armed.Store(false)
		require.Equal(t, published, 2300-countPrefix(locationOriginals(t, db), "dir/"))
		librarytest.RequirePathTrees(t, db)
	}
	require.NoError(t, lib.PublishFileOperation(ctx, operation))
	librarytest.RequirePathTrees(t, db)

	var result []string
	for name, id := range locationOriginals(t, db) {
		result = append(result, fmt.Sprintf("original %s %d", name, id))
	}
	var keys []*FileTrackingKey
	require.NoError(t, db.Find(&keys).Error)
	for _, key := range keys {
		result = append(result, fmt.Sprintf("key %d %x", key.FileID, key.KeyValue))
	}
	slices.Sort(result)
	return result
}

func locationOriginals(t *testing.T, db *gorm.DB) map[string]int64 {
	t.Helper()
	var originals []*FileLocation
	require.NoError(t, db.Where("is_dir = ?", false).Find(&originals).Error)
	result := make(map[string]int64, len(originals))
	for _, original := range originals {
		result[original.Path] = original.FileID
	}
	return result
}
