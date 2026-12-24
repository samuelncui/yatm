package library

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

// longestPath returns a path of the most bytes a path may have. Its three-byte characters are random, so no
// index can make it short by compressing it.
func longestPath(t *testing.T, seed uint64) string {
	t.Helper()
	random := rand.New(rand.NewPCG(seed, 1))
	var path strings.Builder
	for path.Len() < entity.MaxPathBytes-entity.MaxNameBytes {
		for range entity.MaxNameBytes/3 - 1 {
			path.WriteRune(rune(0x4e00 + random.IntN(0x5000)))
		}
		path.WriteByte('/')
	}
	path.WriteString(strings.Repeat("n", entity.MaxPathBytes-path.Len()))
	require.Len(t, path.String(), entity.MaxPathBytes)
	return path.String()
}

func treeVolume(t *testing.T, lib *Library, files ...*MediaFile) *Media {
	t.Helper()
	media, err := lib.CommitMedia(context.Background(), &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111", Profile: entity.NewVolumeProfile("", false)}, mediaFileSource(files...))
	require.NoError(t, err)
	return media
}

func treeFile(path string) *MediaFile {
	return &MediaFile{Path: path, Size: 1, Mode: 0o644, ModTime: time.Unix(1, 0), WriteTime: time.Unix(2, 0)}
}

func positionPaths(positions []*Position) []string {
	paths := make([]string, 0, len(positions))
	for _, position := range positions {
		paths = append(paths, position.Path)
	}
	return paths
}

func storedPositionPaths(t *testing.T, db *gorm.DB, mediaID int64) []string {
	t.Helper()
	var paths []string
	require.NoError(t, db.Model(ModelPosition).Where("media_id = ?", mediaID).Order("path").Pluck("path", &paths).Error)
	return paths
}

func TestLongestPathsOfCopiesStayApart(t *testing.T) {
	// Two paths of the greatest length differ in their last byte alone.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	first := longestPath(t, 1)
	second := first[:len(first)-1] + "o"
	media := treeVolume(t, lib, treeFile(first), treeFile(second))
	librarytest.RequirePathTrees(t, db)

	// Each is found by its path, and a listing goes on behind the first.
	directory, _ := splitPlace(first)
	page, more, err := lib.ListPositionsPage(ctx, media.ID, directory, "", 1)
	require.NoError(t, err)
	require.True(t, more)
	require.Equal(t, []string{first}, positionPaths(page))
	page, more, err = lib.ListPositionsPage(ctx, media.ID, directory, first, 1)
	require.NoError(t, err)
	require.False(t, more)
	require.Equal(t, []string{second}, positionPaths(page))
	exists, isDirectory, err := lib.MediaPaths(ctx, media.ID)(second)
	require.NoError(t, err)
	require.True(t, exists && !isDirectory)

	// A Scan moves one to another path of that length, and the other keeps its place.
	moved := longestPath(t, 2)
	_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanMove, PositionID: page[0].ID,
		Entry: scanEntry(moved, 1, 0o644, time.Unix(1, 0), []byte("second"))}))
	require.NoError(t, err)
	librarytest.RequirePathTrees(t, db)

	// A backup carries both whole paths to another Library, which finds them again.
	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, allEntityTypes()))
	other, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, &backup, false))
	librarytest.RequirePathTrees(t, other)
	require.Equal(t, storedPositionPaths(t, db, media.ID), storedPositionPaths(t, other, media.ID))
	for _, path := range []string{first, moved} {
		exists, isDirectory, err := target.MediaPaths(ctx, media.ID)(path)
		require.NoError(t, err)
		require.True(t, exists && !isDirectory)
	}
}

func TestDirectoryListingPagesByNameWithEqualNames(t *testing.T) {
	// The record of a copy named "a" is older than the directory "a" that took its place, and a page may end
	// between the two.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media := treeVolume(t, lib, treeFile("a"), treeFile("a-b"), treeFile("a.txt"), treeFile("a/one"), treeFile("b/c/two"), treeFile("照片/x"))
	librarytest.RequirePathTrees(t, db)
	for limit := 1; limit <= 7; limit++ {
		var listed []string
		for after, more := "", true; more; {
			page, next, err := lib.ListPositionsPage(ctx, media.ID, "", after, limit)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page), limit)
			listed, more = append(listed, positionPaths(page)...), next
			after = listed[len(listed)-1]
		}
		require.Equal(t, []string{"a", "a/", "a-b", "a.txt", "b/", "照片/"}, listed, "limit %d", limit)
	}

	// A path that is no directory has no children.
	for _, directory := range []string{"a.txt/", "none/", "b/c/two/deeper/"} {
		page, more, err := lib.ListPositionsPage(ctx, media.ID, directory, "", 10)
		require.NoError(t, err)
		require.False(t, more)
		require.Empty(t, page)
	}
}

func TestMediaPagesHoldEveryCopyOnce(t *testing.T) {
	// Every page of all copies, and of the copies of one health, goes on behind the last path.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	files := []*MediaFile{treeFile("a"), treeFile("a/b/1"), treeFile("a/b/2"), treeFile("a/c"), treeFile("d"), treeFile("e/f/g/3")}
	media := treeVolume(t, lib, files...)
	expected := make([]string, 0, len(files))
	for _, file := range files {
		expected = append(expected, file.Path)
	}
	damaged := []string{"a/b/2", "d", "e/f/g/3"}
	require.NoError(t, db.Model(ModelPosition).Where("path IN ?", damaged).Update("health_status", entity.PositionHealth_POSITION_HEALTH_DAMAGED).Error)
	for limit := 1; limit <= len(files)+1; limit++ {
		var listed []string
		for after := ""; ; {
			page, err := lib.ListMediaFilePositions(ctx, media.ID, after, limit)
			require.NoError(t, err)
			listed = append(listed, positionPaths(page)...)
			if len(page) < limit {
				break
			}
			after = listed[len(listed)-1]
		}
		require.ElementsMatch(t, expected, listed)

		listed = nil
		for after, more := "", true; more; {
			page, next, err := lib.ListMediaPositionsByHealth(ctx, media.ID, []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_DAMAGED}, after, limit)
			require.NoError(t, err)
			listed, more = append(listed, positionPaths(page)...), next
			after = listed[len(listed)-1]
		}
		require.ElementsMatch(t, damaged, listed)
	}

	// A copy that is gone still says where to go on; a directory that is gone does not.
	_, err := lib.ListMediaFilePositions(ctx, media.ID, "a/b/gone", 1)
	require.NoError(t, err)
	_, err = lib.ListMediaFilePositions(ctx, media.ID, "a/gone/x", 1)
	require.ErrorIs(t, err, ErrInvalidPage)
}

func TestScanKeepsAMissingCopyBesideItsDirectory(t *testing.T) {
	// Copy "a" is recorded missing, and a Scan finds files below a directory of that name.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media := treeVolume(t, lib, treeFile("a"), treeFile("other"))
	ids := positionIDs(t, lib, media.ID)
	apply := func(applications ...*ScanApplication) {
		t.Helper()
		source, aside, err := lib.CheckScan(ctx, media.ID, scanApplications(applications...))
		require.NoError(t, err)
		require.Empty(t, aside)
		_, err = lib.ApplyScan(ctx, media.ID, 1, source)
		require.NoError(t, err)
		librarytest.RequirePathTrees(t, db)
	}
	entry := func(path string) *entity.ScanEntry {
		return scanEntry(path, 1, 0o644, time.Unix(1, 0), []byte(path))
	}
	apply(&ScanApplication{Action: ScanCheck, PositionID: ids["a"], Health: entity.PositionHealth_POSITION_HEALTH_MISSING})
	apply(&ScanApplication{Action: ScanAdd, Entry: entry("a/b")}, &ScanApplication{Action: ScanAdd, Entry: entry("a/c/d")})
	require.Equal(t, []string{"a", "a/", "a/b", "a/c/", "a/c/d", "other"}, storedPositionPaths(t, db, media.ID))
	stored, err := readTestPosition(lib, ids["a"])
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, stored.HealthStatus)

	// The path is a file again, and the files below it moved away or are gone: their directories go with them.
	ids = positionIDs(t, lib, media.ID)
	apply(&ScanApplication{Action: ScanUpdate, PositionID: ids["a"], Health: entity.PositionHealth_POSITION_HEALTH_HEALTHY, Entry: entry("a")},
		&ScanApplication{Action: ScanMove, PositionID: ids["a/b"], Entry: entry("elsewhere/deep/b")},
		&ScanApplication{Action: ScanRemove, PositionID: ids["a/c/d"]})
	require.Equal(t, []string{"a", "elsewhere/", "elsewhere/deep/", "elsewhere/deep/b", "other"}, storedPositionPaths(t, db, media.ID))
	stored, err = readTestPosition(lib, ids["a"])
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)

	// Removing the last copy leaves no directory, and neither does deleting the Media.
	apply(&ScanApplication{Action: ScanRemove, PositionID: ids["a/b"]})
	require.Equal(t, []string{"a", "other"}, storedPositionPaths(t, db, media.ID))
	apply(&ScanApplication{Action: ScanAdd, Entry: entry("x/y/z")})
	result, err := lib.DeleteMedia(ctx, false, media.ID)
	require.NoError(t, err)
	require.Equal(t, &MediaDeleteResult{Media: 1, Positions: 5}, result)
	require.Empty(t, storedPositionPaths(t, db, media.ID))
}

func TestScanMovesACopyAboveAndBelowItsOwnPath(t *testing.T) {
	// A file becomes the directory of its own copy, and comes back out of it.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media := treeVolume(t, lib, treeFile("a"))
	id := positionIDs(t, lib, media.ID)["a"]
	for _, step := range []struct {
		path   string
		stored []string
	}{
		{"a/a/a", []string{"a/", "a/a/", "a/a/a"}},
		{"a/a", []string{"a/", "a/a"}},
		{"a", []string{"a"}},
	} {
		source, aside, err := lib.CheckScan(ctx, media.ID, scanApplications(&ScanApplication{Action: ScanMove, PositionID: id,
			Entry: scanEntry(step.path, 1, 0o644, time.Unix(1, 0), []byte("a"))}))
		require.NoError(t, err)
		require.Empty(t, aside)
		_, err = lib.ApplyScan(ctx, media.ID, 1, source)
		require.NoError(t, err)
		librarytest.RequirePathTrees(t, db)
		require.Equal(t, step.stored, storedPositionPaths(t, db, media.ID))
	}
}

func TestWalkBelowReadsLargeAndManyDirectories(t *testing.T) {
	// One directory holds more files than a page, beside more directories than one statement reads, and some
	// names are both a file and a directory.
	db, lib := newTestLibrary(t)
	var files []*MediaFile
	for index := range 2*treePageSize + 10 {
		files = append(files, treeFile(fmt.Sprintf("root/large/%05d", index)))
	}
	for index := range treeDirectoryBatch + 50 {
		name := fmt.Sprintf("root/d%03d", index)
		files = append(files, treeFile(name), treeFile(name+"/one"), treeFile(name+"/two/three"))
	}
	files = append(files, treeFile("root/skipped/four"), treeFile("root/skipped/five/six"), treeFile("outside"))
	slices.SortFunc(files, func(a, b *MediaFile) int { return strings.Compare(a.Path, b.Path) })
	media := treeVolume(t, lib, files...)

	tree := newPathTree(db, positionTable, media.ID)
	root, found, err := tree.directoryAt("root")
	require.NoError(t, err)
	require.True(t, found)
	var walked []string
	require.NoError(t, walkBelow(tree, root, func(directory *Position) bool { return directory.Path == "root/skipped/" },
		func(page []*Position) error {
			require.LessOrEqual(t, len(page), treePageSize)
			walked = append(walked, positionPaths(page)...)
			return nil
		}))
	var expected []string
	for _, file := range files {
		if strings.HasPrefix(file.Path, "root/") && !strings.HasPrefix(file.Path, "root/skipped/") {
			expected = append(expected, file.Path)
		}
	}
	require.ElementsMatch(t, expected, walked)

	// The files of one directory come together and by name.
	var last string
	left := make(map[string]bool)
	for _, path := range walked {
		directory, _ := splitPlace(path)
		previous, _ := splitPlace(last)
		if directory != previous {
			require.False(t, left[directory], "%q comes twice", directory)
			left[previous] = true
		} else {
			require.Less(t, last, path)
		}
		last = path
	}
}

func originalPaths(t *testing.T, lib *Library, locationID int64) []string {
	t.Helper()
	var paths []string
	require.NoError(t, lib.WalkLocationOriginals(context.Background(), locationID, "", func(originals []*FileLocation) error {
		for _, original := range originals {
			paths = append(paths, original.Path)
		}
		return nil
	}))
	slices.Sort(paths)
	return paths
}

func observe(t *testing.T, lib *Library, locationID int64, paths ...string) {
	t.Helper()
	slices.Sort(paths)
	entries := make([]*ObservedEntry, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, observedTestEntry(path, "content of "+path[:min(len(path), 40)]))
	}
	_, err := lib.PublishSelectedObservations(context.Background(), locationID, observedTestManifest(entries...), nil)
	require.NoError(t, err)
}

func moveOriginalPath(lib *Library, locationID int64, source, target string) error {
	return lib.PublishFileOperation(context.Background(), &FileOperation{LocationID: locationID,
		Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, SourcePath: source, TargetPath: target})
}

func TestLongestPathsOfOriginalsStayApart(t *testing.T) {
	// Two paths of the greatest length differ in their last byte alone.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	first := longestPath(t, 3)
	second := first[:len(first)-1] + "o"
	observe(t, lib, location.ID, first, second)
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, []string{first, second}, originalPaths(t, lib, location.ID))
	one, err := lib.GetFileLocationAtPath(ctx, location.ID, first)
	require.NoError(t, err)
	other, err := lib.GetFileLocationAtPath(ctx, location.ID, second)
	require.NoError(t, err)
	require.NotEqual(t, one.FileID, other.FileID)

	// Their top directory may take a shorter name, but none that makes the paths too long.
	top, _, _ := strings.Cut(first, "/")
	require.ErrorContains(t, moveOriginalPath(lib, location.ID, top, top+"x"), "exceeds 4096 bytes after the move")
	require.Equal(t, []string{first, second}, originalPaths(t, lib, location.ID))
	require.NoError(t, moveOriginalPath(lib, location.ID, top, "短"))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, []string{"短" + first[len(top):], "短" + second[len(top):]}, originalPaths(t, lib, location.ID))
	require.NoError(t, moveOriginalPath(lib, location.ID, "短", top))

	// A backup carries both whole paths to another Library, which finds them again.
	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, allEntityTypes()))
	require.NotContains(t, backup.String(), "parent_path")
	otherDB, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, &backup, false))
	librarytest.RequirePathTrees(t, otherDB)
	imported, err := target.GetFileLocationAtPath(ctx, location.ID, second)
	require.NoError(t, err)
	require.Equal(t, other.FileID, imported.FileID)
	require.Equal(t, other.Signature, imported.Signature)
}

func TestAStaleOriginalStandsBesideTheDirectoryOfItsPath(t *testing.T) {
	// File "a" is recorded, and a selection below a directory of that name is observed without it.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observe(t, lib, location.ID, "a", "other")
	stale, err := lib.GetFileLocationAtPath(ctx, location.ID, "a")
	require.NoError(t, err)
	observe(t, lib, location.ID, "a/b", "a/c/d")
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, []string{"a", "a/b", "a/c/d", "other"}, originalPaths(t, lib, location.ID))
	kept, err := lib.GetFileLocationAtPath(ctx, location.ID, "a")
	require.NoError(t, err)
	require.Equal(t, stale, kept)

	// A page of the two equal names may end between them.
	var paged []string
	for after := (*FileLocation)(nil); ; {
		page, err := lib.LocationOriginalsPage(ctx, location.ID, after, 1)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		after = page[0]
		paged = append(paged, after.Path)
	}
	require.ElementsMatch(t, []string{"a", "a/b", "a/c/d", "other"}, paged)

	// A backup keeps both.
	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, allEntityTypes()))
	otherDB, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, &backup, false))
	librarytest.RequirePathTrees(t, otherDB)
	require.Equal(t, []string{"a", "a/b", "a/c/d", "other"}, originalPaths(t, target, location.ID))

	// The path is a file again, and a complete observation finds nothing below it.
	entry := observedTestEntry("a", "new content")
	entry.FileID = stale.FileID
	publishComplete(t, lib, location.ID, entry)
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, []string{"a"}, originalPaths(t, lib, location.ID))
	found, err := lib.GetFileLocationAtPath(ctx, location.ID, "a")
	require.NoError(t, err)
	require.Equal(t, stale.FileID, found.FileID)
	require.Equal(t, entry.Signature, found.Signature)
	var rows int64
	require.NoError(t, db.Model(&FileLocation{}).Count(&rows).Error)
	require.EqualValues(t, 1, rows)
}

func TestMovingADirectoryOfOriginalsJoinsTheOneAtItsTarget(t *testing.T) {
	// The target has a neighbor, stale originals at two moved paths, and a file and a directory that take
	// each other's names. "source" itself is also recorded as a file.
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observe(t, lib, location.ID, "source")
	observe(t, lib, location.ID, "source/same", "source/deep/照片/same", "source/deep/new", "source/only/x", "source/swap", "sourcex/kept",
		"target/same", "target/deep/照片/same", "target/deep/neighbor", "target/swap/below", "target/neighbor")
	owners := func() map[string]int64 {
		result := make(map[string]int64)
		for path, id := range locationOriginals(t, db) {
			result[path] = id
		}
		return result
	}
	before := owners()
	require.NoError(t, moveOriginalPath(lib, location.ID, "source", "target"))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, map[string]int64{
		"target": before["source"], "target/same": before["source/same"], "target/deep/照片/same": before["source/deep/照片/same"],
		"target/deep/new": before["source/deep/new"], "target/only/x": before["source/only/x"], "target/swap": before["source/swap"],
		"target/deep/neighbor": before["target/deep/neighbor"], "target/swap/below": before["target/swap/below"],
		"target/neighbor": before["target/neighbor"], "sourcex/kept": before["sourcex/kept"],
	}, owners())

	// Moving into a new directory and back out leaves no trace of the way.
	moved := owners()
	require.NoError(t, moveOriginalPath(lib, location.ID, "target/deep", "x/y/deeper"))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, moved["target/deep/照片/same"], owners()["x/y/deeper/照片/same"])
	require.NoError(t, moveOriginalPath(lib, location.ID, "x/y/deeper", "target/deep"))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, moved, owners())

	// A path without originals moves nothing.
	require.NoError(t, moveOriginalPath(lib, location.ID, "nothing/here", "anywhere"))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, moved, owners())
}

func TestNestedLocationSelectionsYieldEachFileOnce(t *testing.T) {
	// Earlier roots are a directory, a file and a path that is both; the later ones hold them.
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observe(t, lib, location.ID, "a", "z")
	observe(t, lib, location.ID, "a/b/1", "a/b/2", "a/bc", "a/d", "deep/er/4", "e/f/3", "e/g")
	selection := func(path string) *entity.FileSelection {
		return &entity.FileSelection{Scope: entity.FileScope_FILE_SCOPE_ALL, Target: &entity.FileSelection_Location{
			Location: &entity.LocationSelection{LocationId: location.ID, Path: path}}}
	}
	walk := func(paths ...string) ([]string, error) {
		var selections []*entity.FileSelection
		for _, path := range paths {
			selections = append(selections, selection(path))
		}
		var targets []string
		err := lib.WalkOriginalSelections(ctx, selections, func(_ *File, target string) error {
			targets = append(targets, strings.TrimPrefix(target, "Unforged/Everyday/"))
			return nil
		})
		return targets, err
	}
	all := []string{"a", "a/b/1", "a/b/2", "a/bc", "a/d", "deep/er/4", "e/f/3", "e/g", "z"}
	for _, test := range []struct{ roots, expected []string }{
		{[]string{""}, all},
		{[]string{"a/b", "a/d", "e/f/3", ""}, all},
		{[]string{"a/b", "a"}, []string{"a", "a/b/1", "a/b/2", "a/bc", "a/d"}},
		{[]string{"a", "a/b", "a/b/1"}, []string{"a", "a/b/1", "a/b/2", "a/bc", "a/d"}},
		{[]string{"a/b/2", "a/b"}, []string{"a/b/1", "a/b/2"}},
		{[]string{"deep/er", "deep"}, []string{"deep/er/4"}},
	} {
		targets, err := walk(test.roots...)
		require.NoError(t, err)
		// Library names differ from the paths where a file and a directory have one path.
		require.Len(t, targets, len(test.expected), "%q", test.roots)
		slices.Sort(targets)
		require.Equal(t, len(targets), len(slices.Compact(targets)), "%q yields a File twice", test.roots)
	}
	for _, roots := range [][]string{{"missing"}, {"a", "a/missing"}} {
		_, err := walk(roots...)
		require.ErrorContains(t, err, "has no indexed files")
	}
}

func TestDeletingFilesWhileOriginalsArePublished(t *testing.T) {
	// One writer deletes Files whose originals are the last ones of a directory, while another records new
	// originals below it. No original may end without its directory.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	for round := range 20 {
		old, new := fmt.Sprintf("shared/deep/old%02d", round), fmt.Sprintf("shared/deep/new%02d", round)
		observe(t, lib, location.ID, old)
		original, err := lib.GetFileLocationAtPath(ctx, location.ID, old)
		require.NoError(t, err)

		var group errgroup.Group
		group.Go(func() error {
			return resource.ExclusiveTransaction(lib.db.WithContext(ctx), func(tx *gorm.DB) error {
				return deleteFileRows(ctx, tx, []int64{original.FileID})
			})
		})
		group.Go(func() error {
			_, err := lib.PublishSelectedObservations(ctx, location.ID, observedTestManifest(observedTestEntry(new, new)), nil)
			return err
		})
		require.NoError(t, group.Wait())
		librarytest.RequirePathTrees(t, db)
		require.Equal(t, []string{new}, originalPaths(t, lib, location.ID))
		require.NoError(t, lib.PublishRemovals(ctx, location.ID, []string{"shared"}))
		var rows int64
		require.NoError(t, db.Model(&FileLocation{}).Count(&rows).Error)
		require.Zero(t, rows)
	}
}

func TestAnOriginalKeepsItsRow(t *testing.T) {
	// A newer observation, a move found by a Scan and a move by a file operation all write the row that holds the
	// original, and another File's original at the vacated path gets one of its own.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observe(t, lib, location.ID, "one/a", "one/b")
	first, err := lib.GetFileLocationAtPath(ctx, location.ID, "one/a")
	require.NoError(t, err)
	publish := func(path, content string) {
		entry := observedTestEntry(path, content)
		entry.FileID = first.FileID
		_, err := lib.PublishSelectedObservations(ctx, location.ID, observedTestManifest(entry), nil)
		require.NoError(t, err)
	}
	check := func(path string, rows int64) {
		t.Helper()
		found, err := lib.GetFileLocationAtPath(ctx, location.ID, path)
		require.NoError(t, err)
		require.NotNil(t, found)
		require.Equal(t, first.ID, found.ID)
		require.Equal(t, first.FileID, found.FileID)
		var count int64
		require.NoError(t, db.Model(&FileLocation{}).Where("is_dir = ?", false).Count(&count).Error)
		require.Equal(t, rows, count)
		librarytest.RequirePathTrees(t, db)
	}
	publish("one/a", "newer content")
	check("one/a", 2)
	publish("two/deep/a", "newer content")
	check("two/deep/a", 2)
	require.NoError(t, moveOriginalPath(lib, location.ID, "two", "three"))
	check("three/deep/a", 2)
	observe(t, lib, location.ID, "one/a")
	check("three/deep/a", 3)

	// Deleting the File finds its original by the File.
	require.NoError(t, resource.WriteTransaction(db, func(tx *gorm.DB) error { return deleteFileRows(ctx, tx, []int64{first.FileID}) }))
	librarytest.RequirePathTrees(t, db)
	require.Equal(t, []string{"one/a", "one/b"}, originalPaths(t, lib, location.ID))
}
