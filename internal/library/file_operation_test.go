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
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestPublishFileOperationRepeatAfterPartialFailureConverges stops a primitive's publication inside
// its second batch of originals: the first batch stays published, and publishing the same operation
// again moves or retires only the originals still below the source, ending with one run's Catalog.
func TestPublishFileOperationRepeatAfterPartialFailureConverges(t *testing.T) {
	for _, test := range []struct {
		kind   entity.FileOperationKind
		target string
		// fail selects the statement that stops the second batch.
		fail func(tx *gorm.DB, statement string, deletes int64) bool
		// published counts the originals the first batch settled.
		published func(originals map[string]int64) int
	}{
		{entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, "moved",
			func(tx *gorm.DB, statement string, _ int64) bool {
				original, ok := tx.Statement.Dest.(*FileLocation)
				return statement == "update" && ok && original.Path == "moved/01500"
			},
			func(originals map[string]int64) int { return countPrefix(originals, "moved/0") }},
		{entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, ".trash/batch/dir",
			// Each batch retires its originals in chunks of batchSize; the eleventh chunk opens the second.
			func(_ *gorm.DB, statement string, deletes int64) bool {
				return statement == "delete" && deletes == publicationBatch/batchSize+1
			},
			func(originals map[string]int64) int { return 2300 - countPrefix(originals, "dir/") }},
	} {
		t.Run(test.kind.String(), func(t *testing.T) {
			want := fileOperationScenario(t, test.kind, test.target, nil, nil)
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
	fail func(*gorm.DB, string, int64) bool, published func(map[string]int64) int) []string {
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
				if fail(tx, statement, count) {
					tx.AddError(injected)
				}
			}
		}
		require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:fail-update", check("update")))
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:fail-delete", check("delete")))
		armed.Store(true)
		require.ErrorIs(t, lib.PublishFileOperation(ctx, operation), injected)
		armed.Store(false)
		require.Equal(t, publicationBatch, published(locationOriginals(t, db)), "the first batch stays published")
	}
	require.NoError(t, lib.PublishFileOperation(ctx, operation))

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
	require.NoError(t, db.Find(&originals).Error)
	result := make(map[string]int64, len(originals))
	for _, original := range originals {
		result[original.Path] = original.FileID
	}
	return result
}
