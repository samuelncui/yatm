package observation

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestMatchingUsesCompleteOrderedRounds(t *testing.T) {
	// Deliberately disagreeing evidence distinguishes priority from identity proof.
	native := Evidence{Scope: "executor/filesystem", Key: []byte{1}, BirthNS: 7, Generation: 2}
	cases := []struct {
		name  string
		old   []Original
		items []Item
		want  map[string]int64
	}{
		{"all paths before signatures", []Original{{FileID: 1, Path: "gone", Signature: []byte("a")}, {FileID: 2, Path: "stay"}},
			[]Item{{Path: "stay", Signature: []byte("a")}, {Path: "copy", Signature: []byte("a")}}, map[string]int64{"stay": 2, "copy": 1}},
		{"path replacement ignores lower evidence", []Original{{FileID: 1, Path: "stay", Evidence: native}},
			[]Item{{Path: "stay"}, {Path: "moved", Evidence: native}}, map[string]int64{"stay": 1, "moved": 0}},
		{"swapped paths remain organization", []Original{{FileID: 1, Path: "a", Signature: []byte("a")}, {FileID: 2, Path: "b", Signature: []byte("b")}},
			[]Item{{Path: "a", Signature: []byte("b")}, {Path: "b", Signature: []byte("a")}}, map[string]int64{"a": 1, "b": 2}},
		{"observed signature before native", []Original{{FileID: 1, Path: "gone", Signature: []byte("a"), Evidence: native}},
			[]Item{{Path: "by-native", Evidence: native}, {Path: "by-content", Signature: []byte("a")}}, map[string]int64{"by-native": 0, "by-content": 1}},
		{"unknown signature skips to native", []Original{{FileID: 1, Path: "gone", Evidence: native}},
			[]Item{{Path: "a"}, {Path: "b", Evidence: native}}, map[string]int64{"a": 0, "b": 1}},
		{"native candidates use path order", []Original{{FileID: 9, Evidence: native}, {FileID: 2, Evidence: native}},
			[]Item{{Path: "z", Evidence: native}, {Path: "a", Evidence: native}, {Path: "b", Evidence: native}}, map[string]int64{"a": 2, "b": 9, "z": 0}},
		{"native namespace birth and generation are checked", []Original{{FileID: 1, Evidence: native}},
			[]Item{{Path: "scope", Evidence: Evidence{Scope: "other", Key: native.Key, BirthNS: 7, Generation: 2}},
				{Path: "birth", Evidence: Evidence{Scope: native.Scope, Key: native.Key, BirthNS: 8, Generation: 2}},
				{Path: "generation", Evidence: Evidence{Scope: native.Scope, Key: native.Key, BirthNS: 7, Generation: 3}}},
			map[string]int64{"scope": 0, "birth": 0, "generation": 0}},
		{"removed entries cannot be claimed", []Original{{FileID: 1, Path: "gone", Signature: []byte("a")}},
			[]Item{{Path: "gone", Change: entity.ScanChange_SCAN_CHANGE_REMOVED, Signature: []byte("a")}}, map[string]int64{"gone": 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Stage the full observation before running any matching rule.
			db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
			require.NoError(t, err)
			require.NoError(t, db.AutoMigrate(&Item{}))
			require.NoError(t, db.Create(&tc.items).Error)
			store := NewMatchStore(db.Model(&Item{}), "directory", false)
			require.NoError(t, Match(context.Background(), store, candidatePage(tc.old), logrus.New()))

			// Check the complete one-to-one assignment, including observations left for new Files.
			var items []Item
			require.NoError(t, db.Find(&items).Error)
			actual := make(map[string]int64, len(items))
			for _, item := range items {
				actual[item.Path] = item.FileID
			}
			require.Equal(t, tc.want, actual)
		})
	}
}

func TestMatchingPagesKeepFileIDAndPathOrder(t *testing.T) {
	// More than two pages of identical candidates must remain deterministic and one-to-one.
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Item{}))
	var old []Original
	for index := BatchSize * 2; index > 0; index-- {
		old = append(old, Original{FileID: int64(index), Signature: []byte("same")})
		require.NoError(t, db.Create(&Item{Path: fmt.Sprintf("%04d", index), Signature: []byte("same")}).Error)
	}
	resourcetest.CheckPagedReads(t, db, resourcetest.SortExcuse{Plan: "idx_observations_signature (observed_signature=?",
		Reason: "only the observations of one content are sorted"})
	store := NewMatchStore(db.Model(&Item{}), "directory", false)
	require.NoError(t, Match(context.Background(), store, candidatePage(old), logrus.New()))

	// First eligible File and first eligible normalized path win independently of insertion order.
	var rows []Item
	require.NoError(t, db.Order("path").Find(&rows).Error)
	for index, row := range rows {
		require.EqualValues(t, index+1, row.FileID)
	}
}

func candidatePage(rows []Original) Candidates {
	sort.Slice(rows, func(i, j int) bool { return rows[i].FileID < rows[j].FileID })
	return func(_ context.Context, after int64, limit int) ([]*Original, error) {
		var page []*Original
		for i := range rows {
			if rows[i].FileID > after {
				page = append(page, &rows[i])
				if len(page) == limit {
					break
				}
			}
		}
		return page, nil
	}
}

// Without its own index a candidate lookup reads every unassigned observation again.
func TestMatchingLooksUpItemsByKey(t *testing.T) {
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "plans.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	require.NoError(t, db.AutoMigrate(&Item{}))
	store := NewMatchStore(db.Model(&Item{}), "directory", false)
	plans := resourcetest.RecordPlans(t, db)

	_, err = store.FindCandidate(ctx, MatchCriteria{Kind: MatchNative,
		Evidence: Evidence{Scope: "filesystem", Key: []byte("inode"), BirthNS: 1, Generation: 2}})
	require.NoError(t, err)
	recorded := plans()
	require.Len(t, recorded, 1)
	require.Contains(t, recorded[0], "(observed_native_scope=? AND observed_native_key=?)")
}

// A repeated Scan matches every original at its path, so what each of them costs decides how long it takes.
func TestMatchingReadsUnmovedOriginalsByPage(t *testing.T) {
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	require.NoError(t, db.AutoMigrate(&Item{}))
	var old []Original
	var items []Item
	for index := range BatchSize {
		name := fmt.Sprintf("%04d", index)
		old = append(old, Original{FileID: int64(index + 1), Path: name, Signature: []byte("signature " + name)})
		items = append(items, Item{Path: name})
	}
	require.NoError(t, db.CreateInBatches(items, 100).Error)

	reads, writes := 0, 0
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:reads", func(*gorm.DB) { reads++ }))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:writes", func(*gorm.DB) { writes++ }))
	require.NoError(t, Match(context.Background(), NewMatchStore(db.Model(&Item{}), "directory", false), candidatePage(old), nil))
	require.Equal(t, 1, writes, "the claims of a page together")
	require.Equal(t, len(relocationMatchers)+1, reads, "the claims of a page in each round, and its paths once")
	var assigned []int64
	require.NoError(t, db.Model(&Item{}).Order("path").Pluck("matched_file_id", &assigned).Error)
	for index, fileID := range assigned {
		require.EqualValues(t, index+1, fileID)
	}
}
