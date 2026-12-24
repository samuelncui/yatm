package library

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMoveFileRejectsInvalidParentWithoutLosingTree(t *testing.T) {
	// Logical moves must preserve the same acyclic directory-parent contract enforced by import.
	for _, test := range []struct {
		name   string
		parent func(*File, *File, *File) int64
	}{
		{name: "self", parent: func(root, _, _ *File) int64 { return root.ID }},
		{name: "descendant", parent: func(_, child, _ *File) int64 { return child.ID }},
		{name: "regular file", parent: func(_, _, regular *File) int64 { return regular.ID }},
		{name: "missing parent", parent: func(_, _, _ *File) int64 { return 99999 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Create a small valid logical tree and an unrelated regular File.
			ctx := context.Background()
			lib := newJSONLTestLibrary(t)
			root, err := lib.MkdirAll(ctx, 0, "root", 0o755)
			require.NoError(t, err)
			child, err := lib.MkdirAll(ctx, root.ID, "child", 0o755)
			require.NoError(t, err)
			regular := &File{Name: "regular.txt"}
			require.NoError(t, lib.SaveFile(ctx, regular))

			// Reject the illegal destination before making the original root unreachable.
			root.ParentID = test.parent(root, child, regular)
			require.Error(t, lib.MoveFile(ctx, root))
			stored, err := lib.GetFile(ctx, root.ID)
			require.NoError(t, err)
			require.Zero(t, stored.ParentID)
		})
	}
}

func TestListParentsRetainsDeepRootAndRejectsInvalidAncestry(t *testing.T) {
	// Deep valid trees need complete breadcrumbs, including the root used by Trash classification.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	leaf, err := lib.MkdirAll(ctx, 0, strings.Repeat("folder/", 39)+"leaf", 0o755)
	require.NoError(t, err)
	parents, err := lib.ReadFileAncestors(ctx, leaf.ID)
	require.NoError(t, err)
	require.Len(t, parents, 40)
	require.Zero(t, parents[0].ParentID)
	require.Equal(t, leaf.ID, parents[len(parents)-1].ID)

	// Malformed imported or manually edited catalogs must produce an error rather than a partial root.
	cycle := &File{ID: 1000, ParentID: 1000, Name: "cycle", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, lib.SaveFile(ctx, cycle))
	_, err = lib.ReadFileAncestors(ctx, cycle.ID)
	require.ErrorContains(t, err, "exceeds 256 levels")
	var parentID int64
	for index := 0; index <= maxFilePathDepth; index++ {
		file := &File{ID: int64(2000 + index), ParentID: parentID, Name: fmt.Sprintf("deep-%d", index), Kind: entity.FileKind_FILE_KIND_DIRECTORY}
		require.NoError(t, lib.SaveFile(ctx, file))
		parentID = file.ID
	}
	_, err = lib.ReadFileAncestors(ctx, parentID)
	require.ErrorContains(t, err, "exceeds")
}

func TestMoveFileToNestedPathRefusesSelfBeforeCreatingDirectories(t *testing.T) {
	// A nested rename into the moved directory itself names it before any new directory.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	root, err := lib.MkdirAll(ctx, 0, "root", 0o755)
	require.NoError(t, err)
	child, err := lib.MkdirAll(ctx, root.ID, "child", 0o755)
	require.NoError(t, err)

	// Planning refuses the move into itself before allocating the nested directories.
	root.Name = "root/new/renamed"
	require.Error(t, lib.MoveFile(ctx, root))
	created, err := lib.GetByName(ctx, root.ID, "new")
	require.NoError(t, err)
	require.Nil(t, created)
	stored, err := lib.GetFile(ctx, root.ID)
	require.NoError(t, err)
	require.Zero(t, stored.ParentID)
	require.Equal(t, "root", stored.Name)
	storedChild, err := lib.GetFile(ctx, child.ID)
	require.NoError(t, err)
	require.Equal(t, root.ID, storedChild.ParentID)
}

func TestMoveFileToNestedPathCreatesValidNestedDestination(t *testing.T) {
	// A normal nested move keeps the File identity and user metadata while allocating its target directories.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	file := &File{Name: "before.txt", Note: "keep organization"}
	require.NoError(t, lib.SaveFile(ctx, file))
	id := file.ID
	file.Name = "folder/sub/after.txt"
	require.NoError(t, lib.MoveFile(ctx, file))
	require.Equal(t, id, file.ID)
	require.Equal(t, "after.txt", file.Name)

	// The old path disappears, and resolving the complete new path reaches the same File.
	stored, err := lib.GetByPath(ctx, 0, "folder/sub/after.txt")
	require.NoError(t, err)
	require.Equal(t, id, stored.ID)
	require.Equal(t, "keep organization", stored.Note)
	old, err := lib.GetByName(ctx, 0, "before.txt")
	require.NoError(t, err)
	require.Nil(t, old)
}

func TestMoveFileToNestedPathPreservesWhitespaceInsideComponents(t *testing.T) {
	// Whitespace inside a validated full target path belongs to the logical name component.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	file := &File{Name: "before.txt"}
	require.NoError(t, lib.SaveFile(ctx, file))
	file.Name = "folder /after.txt"
	require.NoError(t, lib.MoveFile(ctx, file))

	// Resolving the directory directly avoids any presentation-level path normalization.
	parent, err := lib.GetFile(ctx, file.ParentID)
	require.NoError(t, err)
	require.Equal(t, "folder ", parent.Name)
	unexpected, err := lib.GetByName(ctx, 0, "folder")
	require.NoError(t, err)
	require.Nil(t, unexpected)
}

func TestMoveFileRequiresExistingSource(t *testing.T) {
	// A move is not an upsert, including when nested destination directories would otherwise be allocated.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	file := &File{ID: 99999, Name: "missing.txt"}
	require.ErrorIs(t, lib.MoveFile(ctx, file), ErrFileNotFound)
	file.Name = "new/missing.txt"
	require.ErrorIs(t, lib.MoveFile(ctx, file), ErrFileNotFound)

	// Both entry points leave an empty catalog rather than inventing the requested source identity.
	rows := listTestChildren(t, lib, 0)
	require.Empty(t, rows)
}

func TestMkdirAllCurrentDirectoryAndParentValidation(t *testing.T) {
	// Current-directory requests return an existing identity and never create a literal dot directory.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	root, err := lib.MkdirAll(ctx, 0, ".", 0o755)
	require.NoError(t, err)
	require.Zero(t, root.ID)
	directory, err := lib.MkdirAll(ctx, 0, "folder", 0o755)
	require.NoError(t, err)
	same, err := lib.MkdirAll(ctx, directory.ID, ".", 0o755)
	require.NoError(t, err)
	require.Equal(t, directory.ID, same.ID)
	var dots int64
	require.NoError(t, lib.db.Model(ModelFile).Where("name = ?", ".").Count(&dots).Error)
	require.Zero(t, dots)

	// Invalid parents are rejected even for a no-op path; regular content cannot contain children.
	regular := &File{Name: "regular.txt"}
	require.NoError(t, lib.SaveFile(ctx, regular))
	for _, parentID := range []int64{regular.ID, 99999} {
		for _, name := range []string{".", "child"} {
			_, err := lib.MkdirAll(ctx, parentID, name, 0o755)
			require.Error(t, err)
		}
	}
	for _, name := range []string{"", "..", "../escape", "new/../escape", "/absolute", "new\x00child", "new\xffchild"} {
		_, err := lib.MkdirAll(ctx, directory.ID, name, 0o755)
		require.Error(t, err, name)
	}
	children := listTestChildren(t, lib, directory.ID)
	require.Empty(t, children)
}

func TestLogicalMutationRejectsExistingAncestorCycle(t *testing.T) {
	// Defensive ancestry checks must stop even when inspecting a previously invalid catalog.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	cycle := &File{ID: 100, ParentID: 100, Name: "cycle", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, lib.SaveFile(ctx, cycle))
	file := &File{Name: "kept.txt"}
	require.NoError(t, lib.SaveFile(ctx, file))

	// Both move and mkdir stop at the depth bound without attaching new nodes to the cycle.
	file.ParentID = cycle.ID
	require.ErrorContains(t, lib.MoveFile(ctx, file), "exceeds 256 levels")
	_, err := lib.MkdirAll(ctx, cycle.ID, "new", 0o755)
	require.ErrorContains(t, err, "cycle")
	stored, err := lib.GetFile(ctx, file.ID)
	require.NoError(t, err)
	require.Zero(t, stored.ParentID)
}

func TestDirectoryMergeKeepsASourceThatGainedAChildAfterPlanning(t *testing.T) {
	// A Job can publish into a merged source directory between the plan and its removal; the source
	// then stays with the newcomer, and repeating the merge places it.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	target, err := lib.MkdirAll(ctx, 0, "merged", 0o755)
	require.NoError(t, err)
	source, err := lib.MkdirAll(ctx, 0, "container/merged", 0o755)
	require.NoError(t, err)
	createFileRows(t, db, &File{ParentID: source.ID, Name: "planned", Kind: entity.FileKind_FILE_KIND_REGULAR})

	temporary, err := resource.OpenTemporaryDB(lib.work, "merge-test-")
	require.NoError(t, err)
	defer func() { require.NoError(t, temporary.Close()) }()
	engine, err := treeops.New(ctx, temporary.DB, lib.FileTree(), treeops.Options{})
	require.NoError(t, err)
	request := treeops.Request{Kind: treeops.Move, Sources: []string{strconv.FormatInt(source.ID, 10)}, Destination: "0"}
	require.NoError(t, engine.Prepare(ctx, request))
	late := &File{ParentID: source.ID, Name: "late", Kind: entity.FileKind_FILE_KIND_REGULAR}
	createFileRows(t, db, late)
	outcomes := make(map[treeops.Kind]string)
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error {
		var step struct{ Kind treeops.Kind }
		require.NoError(t, temporary.DB.Table("steps").Select("kind").Where("id = ?", result.ID).Take(&step).Error)
		outcomes[step.Kind] = result.Outcome
		return nil
	}))
	require.Equal(t, map[treeops.Kind]string{treeops.Move: treeops.Succeeded, treeops.RemoveEmpty: treeops.Failed}, outcomes)
	stored, err := lib.GetFile(ctx, late.ID)
	require.NoError(t, err)
	require.Equal(t, source.ID, stored.ParentID)
	_, err = lib.GetFile(ctx, source.ID)
	require.NoError(t, err)

	// The repeat merges the newcomer and removes the emptied source.
	sourceID := source.ID
	source.ParentID = 0
	require.NoError(t, lib.MoveFile(ctx, source))
	require.Equal(t, target.ID, source.ID)
	stored, err = lib.GetFile(ctx, late.ID)
	require.NoError(t, err)
	require.Equal(t, target.ID, stored.ParentID)
	var remaining int64
	require.NoError(t, db.Model(ModelFile).Where("id = ?", sourceID).Count(&remaining).Error)
	require.Zero(t, remaining)
	require.Len(t, listTestChildren(t, lib, target.ID), 2)
}

func TestFileMergeFailsWhenTheTargetGainedAnOriginalAfterPlanning(t *testing.T) {
	// Planning merges the source because only it has an original; the target gaining one before the
	// merge runs fails the merge and leaves both Files as they were.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := &Location{Name: "Originals", ExecutorID: "local", RootPath: "/originals"}
	require.NoError(t, lib.CreateLocation(ctx, location))
	directory, err := lib.MkdirAll(ctx, 0, "to", 0o755)
	require.NoError(t, err)
	source := &File{Name: "a.txt", Kind: entity.FileKind_FILE_KIND_REGULAR, Note: "source"}
	target := &File{ParentID: directory.ID, Name: "a.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	createFileRows(t, db, source, target)
	require.NoError(t, db.Create(&FileVersion{FileID: source.ID, Signature: []byte("source")}).Error)
	require.NoError(t, db.Create(&FileLocation{FileID: source.ID, LocationID: location.ID, Path: "source.txt"}).Error)

	temporary, err := resource.OpenTemporaryDB(lib.work, "merge-test-")
	require.NoError(t, err)
	defer func() { require.NoError(t, temporary.Close()) }()
	engine, err := treeops.New(ctx, temporary.DB, lib.FileTree(), treeops.Options{MergeFiles: true})
	require.NoError(t, err)
	require.NoError(t, engine.Prepare(ctx, treeops.Request{Kind: treeops.Move, Sources: []string{strconv.FormatInt(source.ID, 10)},
		Destination: strconv.FormatInt(directory.ID, 10)}))
	require.NoError(t, db.Create(&FileLocation{FileID: target.ID, LocationID: location.ID, Path: "target.txt"}).Error)
	var results []treeops.Result
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error {
		results = append(results, result)
		return nil
	}))
	require.Len(t, results, 1)
	require.Equal(t, treeops.Failed, results[0].Outcome)
	require.Equal(t, "to/a.txt", results[0].Target.Path)
	require.Contains(t, results[0].Error, "both Files have an original")

	// The source keeps its place, Note, version and original; the target keeps its own original.
	stored, err := lib.GetFile(ctx, source.ID)
	require.NoError(t, err)
	require.Zero(t, stored.ParentID)
	require.Equal(t, "source", stored.Note)
	var versions int64
	require.NoError(t, db.Model(&FileVersion{}).Where("file_id = ?", source.ID).Count(&versions).Error)
	require.EqualValues(t, 1, versions)
	var originals []FileLocation
	require.NoError(t, db.Where("is_dir = ?", false).Order("file_id").Find(&originals).Error)
	require.Len(t, originals, 2)
	require.Equal(t, []string{"source.txt", "target.txt"}, []string{originals[0].Path, originals[1].Path})
}

// newPermanentTree builds a Library whose Trash holds directory "kept" with nested, empty and
// populated directories, perDirectory Files in each populated one and directory "other" beside it.
// File n has n%3 saved versions with one save observation each, a tag, and an original and a
// tracking key when n is even. A File outside Trash and a Position share the first saved content.
// It returns the Library, its database and the IDs of "kept", one of its Files and "other".
func newPermanentTree(t *testing.T, perDirectory int) (*Library, *gorm.DB, []int64) {
	t.Helper()
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := &Location{Name: "Originals", ExecutorID: "local", RootPath: "/originals"}
	require.NoError(t, lib.CreateLocation(ctx, location))
	kept, err := lib.MkdirAll(ctx, 0, "kept", 0o755)
	require.NoError(t, err)
	other, err := lib.MkdirAll(ctx, 0, "other", 0o755)
	require.NoError(t, err)
	directories := []*File{kept, other}
	for _, name := range []string{"a", "a/b", "a/b/c", "d"} {
		directory, err := lib.MkdirAll(ctx, kept.ID, name, 0o755)
		require.NoError(t, err)
		directories = append(directories, directory)
	}
	_, err = lib.MkdirAll(ctx, kept.ID, "a/empty", 0o755)
	require.NoError(t, err)
	var keptFile int64
	index := 0
	for _, directory := range directories {
		for range perDirectory {
			file := &File{ParentID: directory.ID, Name: fmt.Sprintf("f%05d", index), Kind: entity.FileKind_FILE_KIND_REGULAR}
			createFileRows(t, db, file)
			for saved := range index % 3 {
				version := &FileVersion{FileID: file.ID, Signature: []byte(fmt.Sprintf("saved/%d/%d", index, saved)), Size: int64(index)}
				require.NoError(t, db.Create(version).Error)
				require.NoError(t, db.Create(&FileVersionArchive{VersionID: version.ID, ArchivedAtNS: int64(1000 + index)}).Error)
			}
			if index%2 == 0 {
				require.NoError(t, db.Create(&FileLocation{FileID: file.ID, LocationID: location.ID, Path: fmt.Sprintf("o/%05d", index)}).Error)
				require.NoError(t, db.Create(&FileTrackingKey{FileID: file.ID, Kind: TrackingNative, Scope: "s", KeyValue: []byte(strconv.Itoa(index))}).Error)
			}
			require.NoError(t, db.Create(&FileTag{FileID: file.ID, Tag: "kept"}).Error)
			if directory.ID == directories[3].ID && keptFile == 0 {
				keptFile = file.ID
			}
			index++
		}
	}
	outside := &File{Name: "outside", Kind: entity.FileKind_FILE_KIND_REGULAR}
	createFileRows(t, db, outside)
	require.NoError(t, db.Create(&FileVersion{FileID: outside.ID, Signature: []byte("saved/1/0")}).Error)
	require.NoError(t, db.Create(&Position{MediaID: 1, Signature: []byte("saved/1/0"), Path: "copy"}).Error)
	require.NoError(t, trashFiles(ctx, lib, kept.ID, other.ID))
	return lib, db, []int64{kept.ID, keptFile, other.ID}
}

// preparePermanent plans a permanent Remove of the given entries.
func preparePermanent(t *testing.T, lib *Library, ids ...int64) (*treeops.Engine, *resource.TemporaryDB) {
	t.Helper()
	return preparePermanentWith(t, lib, lib.FileTree(), ids...)
}

// preparePermanentWith plans a permanent Remove of the given entries for store.
func preparePermanentWith(t *testing.T, lib *Library, store treeops.Store, ids ...int64) (*treeops.Engine, *resource.TemporaryDB) {
	t.Helper()
	temporary, err := resource.OpenTemporaryDB(lib.work, "permanent-test-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, temporary.Close()) })
	engine, err := treeops.New(context.Background(), temporary.DB, store, treeops.Options{Purge: true})
	require.NoError(t, err)
	refs := make([]string, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, strconv.FormatInt(id, 10))
	}
	require.NoError(t, engine.Prepare(context.Background(), treeops.Request{Kind: treeops.Delete, Sources: refs}))
	return engine, temporary
}

// failingWalk fails the walk of children once it has listed calls directories.
type failingWalk struct {
	treeops.Store
	calls int
}

func (s *failingWalk) WalkChildren(ctx context.Context, node treeops.Node, use func(treeops.Node) error) error {
	s.calls--
	if s.calls == -1 {
		return errors.New("injected walk failure")
	}
	return s.Store.WalkChildren(ctx, node, use)
}

func TestPermanentRemovalDeletesAWideDirectoryAcrossBatchesAndPages(t *testing.T) {
	// One directory holds more children than a batch and a page together, so batches commit
	// between pages of its children; every child goes, before the directory, each reported once.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	wide, err := lib.MkdirAll(ctx, 0, "wide", 0o755)
	require.NoError(t, err)
	count := treeops.PurgeBatch + treeops.PageSize + 1
	for index := range count {
		createFileRows(t, db, &File{ParentID: wide.ID, Name: fmt.Sprintf("f%05d", index), Kind: entity.FileKind_FILE_KIND_REGULAR})
	}
	require.NoError(t, trashFiles(ctx, lib, wide.ID))
	engine, _ := preparePermanent(t, lib, wide.ID)
	var results []treeops.Result
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error { results = append(results, result); return nil }))
	require.Len(t, results, count+1)
	seen := map[int64]bool{}
	for index, result := range results {
		require.Equal(t, treeops.Succeeded, result.Outcome)
		require.EqualValues(t, index+1, result.ID)
		require.False(t, seen[result.FileID])
		seen[result.FileID] = true
	}
	require.Equal(t, wide.ID, results[len(results)-1].FileID, "the directory goes last")
	var left int64
	require.NoError(t, db.Model(ModelFile).Where("id = ? OR parent_id = ?", wide.ID, wide.ID).Count(&left).Error)
	require.Zero(t, left)
}

func TestPermanentRemovalReportsAFailedWalkAndRunsLaterRoots(t *testing.T) {
	// A walk that cannot read further reports what it walked as not executed and its root as
	// failed; the next root still runs and the request completes.
	ctx := context.Background()
	lib, db, selected := newPermanentTree(t, 3)
	engine, _ := preparePermanentWith(t, lib, &failingWalk{Store: lib.FileTree(), calls: 2}, selected[0], selected[2])
	var results []treeops.Result
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error { results = append(results, result); return nil }))
	var failedRoot bool
	for _, result := range results {
		if result.Outcome == treeops.Failed && result.Source.FileID == selected[0] {
			failedRoot = true
			require.Contains(t, result.Error, "injected walk failure")
		}
	}
	require.True(t, failedRoot, "the first root is reported as failed")
	var other int64
	require.NoError(t, db.Model(ModelFile).Where("id = ?", selected[2]).Count(&other).Error)
	require.Zero(t, other, "the later root is still deleted")
	var kept int64
	require.NoError(t, db.Model(ModelFile).Where("id = ?", selected[0]).Count(&kept).Error)
	require.EqualValues(t, 1, kept, "the failed root keeps what it did not delete")
}

// recordedPurge records the entries a permanent Remove passes to Purge and deletes nothing.
type recordedPurge struct {
	treeops.Store
	nodes []treeops.Node
}

func (s *recordedPurge) Purge(_ context.Context, nodes []treeops.Node) error {
	s.nodes = append(s.nodes, nodes...)
	return nil
}

// removedEntries lists, in deletion order, the entries a permanent Remove of ids deletes, without
// deleting them.
func removedEntries(t *testing.T, lib *Library, ids ...int64) []treeops.Node {
	t.Helper()
	store := &recordedPurge{Store: lib.FileTree()}
	engine, _ := preparePermanentWith(t, lib, store, ids...)
	require.NoError(t, engine.Run(context.Background(), func(treeops.Result) error { return nil }))
	return store.nodes
}

func TestCountPermanentRemovalMatchesTheRemoval(t *testing.T) {
	// The confirmation counts what the Remove deletes: its Files, its directories and their saved
	// versions, counting an entry selected with its ancestor once.
	lib, db, selected := newPermanentTree(t, 7)
	ctx := context.Background()
	for _, ids := range [][]int64{{selected[0]}, selected, {selected[1]}, {selected[2], selected[0]}} {
		var files, directories, versions int64
		var regular []int64
		for _, node := range removedEntries(t, lib, ids...) {
			if node.Directory {
				directories++
				continue
			}
			files++
			regular = append(regular, node.FileID)
		}
		require.NoError(t, db.Model(&FileVersion{}).Where("file_id IN ?", regular).Count(&versions).Error)
		require.NotZero(t, files)
		countedFiles, countedDirectories, countedVersions, err := lib.CountPermanentRemoval(ctx, ids)
		require.NoError(t, err)
		require.Equal(t, []int64{files, directories, versions}, []int64{countedFiles, countedDirectories, countedVersions}, "%v", ids)
	}
}

// libraryRows lists the identifying columns of every row the permanent removal can touch.
func libraryRows(t *testing.T, db *gorm.DB) map[string][]string {
	t.Helper()
	result := make(map[string][]string)
	for table, columns := range map[string]string{"files": "id, parent_id", "file_versions": "id, file_id",
		"file_version_archives": "version_id, archived_at_ns", "file_tags": "file_id, tag", "file_locations": "file_id, path",
		"file_tracking_keys": "file_id, kind", "positions": "id, media_id"} {
		var rows []map[string]any
		require.NoError(t, db.Table(table).Select(columns).Order(columns).Find(&rows).Error)
		for _, row := range rows {
			result[table] = append(result[table], fmt.Sprint(row))
		}
	}
	return result
}

// deletedRows lists, by table, the rows of before that after no longer holds.
func deletedRows(before, after map[string][]string) map[string][]string {
	deleted := make(map[string][]string)
	for table, rows := range before {
		left := make(map[string]bool, len(after[table]))
		for _, row := range after[table] {
			left[row] = true
		}
		for _, row := range rows {
			if !left[row] {
				deleted[table] = append(deleted[table], row)
			}
		}
	}
	return deleted
}

func TestPermanentPurgeBatchesDeleteTheSameRows(t *testing.T) {
	// Batched deletion removes exactly the rows that deleting each removed entry alone removes, and
	// reports every entry as itself.
	ctx := context.Background()
	batched, batchedDB, selected := newPermanentTree(t, 2*treeops.PageSize/5)
	single, singleDB, _ := newPermanentTree(t, 2*treeops.PageSize/5)
	batchedBefore, singleBefore := libraryRows(t, batchedDB), libraryRows(t, singleDB)
	planned := removedEntries(t, batched, selected[0])
	require.NotEmpty(t, planned)
	engine, _ := preparePermanent(t, batched, selected[0])
	var results []treeops.Result
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error { results = append(results, result); return nil }))

	// The reference deletes the same entries one at a time with the single-entry statements. The
	// deleted rows are compared, not the remaining ones: each fixture's Trash checkpoints are named
	// by the second of their detach, so the rows beside the removed tree can differ between them.
	reference := removedEntries(t, single, selected[0])
	require.Len(t, reference, len(planned))
	require.NoError(t, singleDB.Transaction(func(tx *gorm.DB) error {
		for _, node := range reference {
			if err := deleteFileRows(ctx, tx, []int64{node.FileID}); err != nil {
				return err
			}
		}
		return nil
	}))
	require.Equal(t, deletedRows(singleBefore, libraryRows(t, singleDB)), deletedRows(batchedBefore, libraryRows(t, batchedDB)))
	require.Len(t, results, len(planned))
	for index, result := range results {
		require.Equal(t, treeops.Succeeded, result.Outcome)
		require.Equal(t, planned[index].FileID, result.FileID)
		require.Equal(t, planned[index].Path, result.Target.Path)
	}
	var kept int64
	require.NoError(t, batchedDB.Model(ModelFile).Where("id = ?", selected[0]).Count(&kept).Error)
	require.Zero(t, kept)
}

func TestMoveDirectoryKeepsTheAncestryBound(t *testing.T) {
	// A moved directory's deepest descendant keeps at most the bounded number of ancestors; a refused
	// move leaves the tree and its created destination directories unchanged.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	parent, err := lib.MkdirAll(ctx, 0, strings.Repeat("p/", maxFilePathDepth-8)+"p", 0o755)
	require.NoError(t, err)
	for height, allowed := range map[int]bool{6: true, 7: false} {
		t.Run(fmt.Sprintf("height=%d", height), func(t *testing.T) {
			name := fmt.Sprintf("moved-%d", height)
			moved, err := lib.MkdirAll(ctx, 0, name, 0o755)
			require.NoError(t, err)
			_, err = lib.MkdirAll(ctx, moved.ID, strings.TrimSuffix(strings.Repeat("c/", height), "/"), 0o755)
			require.NoError(t, err)

			// The created directory and its ancestors are 250 directories, so the moved
			// directory gets 250 ancestors and its deepest descendant 250 plus its height.
			created := fmt.Sprintf("new-%d", height)
			moved.ParentID, moved.Name = parent.ID, created+"/"+name
			err = lib.MoveFile(ctx, moved)
			if allowed {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "would exceed 256 levels")
			stored, err := lib.GetFile(ctx, moved.ID)
			require.NoError(t, err)
			require.Zero(t, stored.ParentID)
			allocated, err := lib.GetByName(ctx, parent.ID, created)
			require.NoError(t, err)
			require.Nil(t, allocated)
		})
	}

	// Renaming a deep directory in place needs no depth query and still succeeds.
	deep, err := lib.GetByPath(ctx, 0, strings.Repeat("p/", maxFilePathDepth-8)+"p/new-6/moved-6")
	require.NoError(t, err)
	deep.Name = "renamed"
	require.NoError(t, lib.MoveFile(ctx, deep))
}

// newWidePermanentTree seeds, in one transaction, a Trash directory holding files Files a hundred to
// a directory, each with one saved version, its save observation and a tag, and returns the
// Library, its database and the selected directory.
func newWidePermanentTree(t *testing.T, files int) (*Library, *gorm.DB, int64) {
	t.Helper()
	db, lib := newTestLibrary(t)
	root, err := lib.MkdirAll(context.Background(), 0, "wide", 0o755)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < files; start += 100 {
			directory := &fileRow{ParentID: root.ID, Name: fmt.Sprintf("d%05d", start/100), Kind: entity.FileKind_FILE_KIND_DIRECTORY}
			if err := tx.Create(directory).Error; err != nil {
				return err
			}
			rows := make([]*fileRow, 0, 100)
			for index := start; index < min(start+100, files); index++ {
				rows = append(rows, &fileRow{ParentID: directory.ID, Name: fmt.Sprintf("f%06d", index), Kind: entity.FileKind_FILE_KIND_REGULAR})
			}
			if err := tx.Create(&rows).Error; err != nil {
				return err
			}
			versions := make([]*FileVersion, 0, len(rows))
			tags := make([]*FileTag, 0, len(rows))
			for _, row := range rows {
				versions = append(versions, &FileVersion{FileID: row.ID, Signature: []byte(row.Name)})
				tags = append(tags, &FileTag{FileID: row.ID, Tag: "kept"})
			}
			if err := tx.Create(&versions).Error; err != nil {
				return err
			}
			archived := make([]*FileVersionArchive, 0, len(versions))
			for _, version := range versions {
				archived = append(archived, &FileVersionArchive{VersionID: version.ID, ArchivedAtNS: 1000 + version.ID})
			}
			if err := tx.Create(&archived).Error; err != nil {
				return err
			}
			if err := tx.Create(&tags).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, trashFiles(context.Background(), lib, root.ID))
	return lib, db, root.ID
}

// interruptedPurge fails one Purge batch inside its transaction, after the batch's dependent rows
// were deleted and before its File rows are.
type interruptedPurge struct {
	treeops.Store
	calls, failAt int
	armed         bool
}

func (s *interruptedPurge) Purge(ctx context.Context, nodes []treeops.Node) error {
	s.calls++
	s.armed = s.calls == s.failAt
	return s.Store.Purge(ctx, nodes)
}

func TestPermanentPurgeContinuesAfterAnInterruptedBatch(t *testing.T) {
	// Each batch commits on its own: a failure in the third keeps the first two, rolls the third back
	// whole and leaves a valid tree; repeating the permanent Remove ends with the same Catalog as
	// one uninterrupted run.
	ctx := context.Background()
	files := 3*treeops.PurgeBatch + 300
	interrupted, interruptedDB, selected := newWidePermanentTree(t, files)
	reference, referenceDB, _ := newWidePermanentTree(t, files)
	store := &interruptedPurge{Store: interrupted.FileTree(), failAt: 3}
	require.NoError(t, interruptedDB.Callback().Delete().Before("gorm:delete").Register("interrupt-purge", func(tx *gorm.DB) {
		if store.armed && tx.Statement.Table == "files" {
			store.armed = false
			tx.AddError(fmt.Errorf("injected purge failure"))
		}
	}))
	engine, _ := preparePermanentWith(t, interrupted, store, selected)
	outcomes := make(map[string]int)
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error { outcomes[result.Outcome]++; return nil }))
	entries := files + (files+99)/100 + 1
	require.Equal(t, map[string]int{treeops.Succeeded: 2 * treeops.PurgeBatch, treeops.Failed: treeops.PurgeBatch,
		treeops.Unprocessed: entries - 3*treeops.PurgeBatch}, outcomes)

	// The remaining entries keep their parents, versions, save observations and tags; besides them
	// only the Trash, its checkpoint and the container remain.
	var rows, remaining, orphans, versions, archives, tags int64
	require.NoError(t, interruptedDB.Model(ModelFile).Count(&rows).Error)
	require.EqualValues(t, entries-2*treeops.PurgeBatch+3, rows)
	require.NoError(t, interruptedDB.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&remaining).Error)
	require.NoError(t, interruptedDB.Raw(`SELECT COUNT(*) FROM files f WHERE f.parent_id NOT IN (0, ?) AND NOT EXISTS (SELECT 1 FROM files p WHERE p.id = f.parent_id)`, TrashFileID).Scan(&orphans).Error)
	require.Zero(t, orphans)
	require.NoError(t, interruptedDB.Model(&FileVersion{}).Count(&versions).Error)
	require.NoError(t, interruptedDB.Model(&FileVersionArchive{}).Count(&archives).Error)
	require.NoError(t, interruptedDB.Model(ModelFileTag).Count(&tags).Error)
	require.Equal(t, []int64{remaining, remaining, remaining}, []int64{versions, archives, tags})

	// A repeated permanent Remove plans what remains and finishes like an uninterrupted one.
	engine, _ = preparePermanent(t, interrupted, selected)
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error {
		require.Equal(t, treeops.Succeeded, result.Outcome, result.Error)
		return nil
	}))
	engine, _ = preparePermanent(t, reference, selected)
	require.NoError(t, engine.Run(ctx, func(result treeops.Result) error {
		require.Equal(t, treeops.Succeeded, result.Outcome, result.Error)
		return nil
	}))
	require.Equal(t, libraryRows(t, referenceDB), libraryRows(t, interruptedDB))
}

func TestMkdirReusesADirectoryCommittedAfterItsRead(t *testing.T) {
	// A directory another writer commits between mkdir's read and its insert is reused; the unique
	// index rejection is that path's normal outcome and writes nothing to the database logger. SQLite has no
	// second writer during a transaction, so there the directory comes from the same one.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	var logged bytes.Buffer
	db.Logger = logger.New(log.New(&logged, "", 0), logger.Config{LogLevel: logger.Error})
	callback, committed := "test:mkdir-after-read", int64(0)
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		row, ok := tx.Statement.Dest.(*fileRow)
		if !ok || row.ID != 0 || committed != 0 || !slices.Contains(tx.Statement.Vars, any("shared")) {
			return
		}
		other := &fileRow{ParentID: Root.ID, Name: "shared", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
		writer := db
		if tx.Dialector.Name() == "sqlite" {
			writer = tx
		}
		require.NoError(t, writer.Session(&gorm.Session{NewDB: true}).Create(other).Error)
		committed = other.ID
	}))
	defer func() { require.NoError(t, db.Callback().Query().Remove(callback)) }()

	dir, err := lib.MkdirAll(ctx, Root.ID, "shared", 0o755)
	require.NoError(t, err)
	require.Positive(t, committed)
	require.Equal(t, committed, dir.ID)
	require.Empty(t, logged.String())
}

func TestMoveRefusesAFolderTakingTheTrashName(t *testing.T) {
	// The Library root name of Trash belongs to it, whether or not the Trash exists yet and
	// whatever the folder holds.
	for _, test := range []struct {
		name         string
		trash, child bool
	}{
		{name: "empty folder", trash: true},
		{name: "folder with a file", trash: true, child: true},
		{name: "before the first removal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db, lib := newTestLibrary(t)
			if test.trash {
				_, err := lib.newTrash(ctx, db)
				require.NoError(t, err)
			}
			folder, err := lib.MkdirAll(ctx, 0, "holds/"+TrashName, 0o755)
			require.NoError(t, err)
			note := "mine"
			require.NoError(t, lib.EditFileMetadata(ctx, []int64{folder.ID}, FileMetadataEdit{Note: &note}))
			if test.child {
				require.NoError(t, createFileRow(db, &File{ParentID: folder.ID, Name: "file.txt"}))
			}

			folder.ParentID = 0
			require.ErrorContains(t, lib.MoveFile(ctx, folder), "is reserved for Trash")
			stored, err := lib.GetByPath(ctx, 0, "holds/"+TrashName)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, note, stored.Note)
			if test.trash {
				trash, err := lib.GetFile(ctx, TrashFileID)
				require.NoError(t, err)
				require.Empty(t, trash.Note)
			}
		})
	}
}
