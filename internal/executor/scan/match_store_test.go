package scan

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor/observation"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestEntryMatchStoreMapsOwnedSchemaAndScope(t *testing.T) {
	// Both consumers must preserve their own table and Location scope.
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "state.db"))
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Entry{}))
	evidence := observation.Evidence{
		Scope: "executor/filesystem", Key: []byte{1}, BirthNS: 7, Generation: 2,
	}
	require.NoError(t, db.Create([]*Entry{
		{LocationID: 1, Path: "b.txt", ObservedSignature: []byte("signature"), ObservedNative: evidence, ObservedSize: 3},
		{LocationID: 2, Path: "a.txt", ObservedSignature: []byte("signature"), ObservedNative: evidence},
	}).Error)
	store := observation.NewMatchStore(db.Model(&Entry{}), "location_id", 1)

	// Every shared rule sees only the admitted Location.
	criteria := []observation.MatchCriteria{
		{Kind: observation.MatchSignature, Signature: []byte("signature")},
		{Kind: observation.MatchNative, Evidence: evidence},
	}
	for _, value := range criteria {
		candidate, err := store.FindCandidate(ctx, value)
		require.NoError(t, err)
		require.NotNil(t, candidate)
		require.Equal(t, "b.txt", candidate.Path)
	}

	found, err := store.AtPaths(ctx, []string{"a.txt", "b.txt", "c.txt"})
	require.NoError(t, err)
	require.Len(t, found, 1)

	// Assignment updates matching evidence without touching a different Location.
	require.NoError(t, store.Assign(ctx, []observation.Claim{{ID: found["b.txt"].ID, FileID: 41, Signature: []byte("carried")}}))
	claimed, err := store.Claimed(ctx, []int64{0, 40, 41})
	require.NoError(t, err)
	require.Equal(t, map[int64]bool{41: true}, claimed)
	found, err = store.AtPaths(ctx, []string{"b.txt"})
	require.NoError(t, err)
	require.Empty(t, found, "an assigned observation is no candidate")

	var inside, outside Entry
	require.NoError(t, db.Where("location_id = ?", 1).First(&inside).Error)
	require.NoError(t, db.Where("location_id = ?", 2).First(&outside).Error)
	require.Equal(t, int64(41), inside.MatchedFileID)
	require.Equal(t, []byte("carried"), inside.ObservedSignature)
	require.Zero(t, outside.MatchedFileID)
}

// A lookup through the Location reads every entry of it again, so a moved directory takes quadratic time.
func TestEntryMatchingLooksUpByKey(t *testing.T) {
	ctx := context.Background()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "plans.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resource.CloseDB(db) })
	require.NoError(t, db.AutoMigrate(&Entry{}))
	removed := &Entry{LocationID: 1, Path: "gone", MatchedChange: entity.ScanChange_SCAN_CHANGE_REMOVED,
		MatchedDetail: &entity.ScanMatchedDetail{Prior: &entity.ObservedEntry{FileId: 7}}}
	require.NoError(t, db.Create(removed).Error)
	store := observation.NewMatchStore(db.Model(&Entry{}), "location_id", 1)
	plans := resourcetest.RecordPlans(t, db)
	require.Equal(t, "sqlite", db.Dialector.Name())
	used := func(index string) {
		t.Helper()
		recorded := plans()
		require.Len(t, recorded, 1)
		require.Contains(t, recorded[0], index)
	}

	// Claims and candidates take the index of the key they name; a path takes the path index.
	_, err = store.Claimed(ctx, []int64{7, 8})
	require.NoError(t, err)
	used("idx_entries_matched_file_id (matched_file_id=?)")
	_, err = store.AtPaths(ctx, []string{"a", "b"})
	require.NoError(t, err)
	used("idx_entries_path (location_id=? AND path=?)")
	for _, lookup := range []struct {
		criteria observation.MatchCriteria
		index    string
	}{
		{observation.MatchCriteria{Kind: observation.MatchSignature, Signature: []byte("signature")},
			"idx_entries_observed_signature (observed_signature=?)"},
		{observation.MatchCriteria{Kind: observation.MatchNative,
			Evidence: observation.Evidence{Scope: "filesystem", Key: []byte("inode"), BirthNS: 1, Generation: 2}},
			"idx_entries_native (observed_native_scope=? AND observed_native_key=?)"},
	} {
		_, err = store.FindCandidate(ctx, lookup.criteria)
		require.NoError(t, err)
		used(lookup.index)
	}
	require.NoError(t, store.Assign(ctx, []observation.Claim{{ID: removed.ID + 1, FileID: 7}}))
	used("INTEGER PRIMARY KEY (rowid=?)")

	// A vanished copy looks for the added entry of its content.
	_, err = (&runner{db: db}).addedCopy(ctx, []byte("signature"))
	require.NoError(t, err)
	used("idx_entries_observed_signature (observed_signature=?)")

	// Publication asks which of one page of absent originals another path claims.
	stage := &locationStage{runner: &runner{db: db}}
	require.NoError(t, stage.absent(1)(ctx, func(*library.ObservedEntry) error { return nil }))
	recorded := plans()
	require.Len(t, recorded, 3)
	require.Contains(t, recorded[1], "idx_entries_matched_file_id (matched_file_id=?)")
}
