package library

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func copyTestDir(t *testing.T, db *gorm.DB, parent *File, name string) *File {
	t.Helper()
	dir := &File{ParentID: parent.ID, Name: name, Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, createFileRow(db, dir))
	return dir
}

// copyTestFile creates a File, saved with the content unless it is empty.
func copyTestFile(t *testing.T, db *gorm.DB, parent *File, name, content string) *File {
	t.Helper()
	file := &File{ParentID: parent.ID, Name: name, Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, createFileRow(db, file))
	if content != "" {
		saveTestVersion(t, db, file.ID, content, 100, 200)
	}
	return file
}

func saveTestVersion(t *testing.T, db *gorm.DB, fileID int64, content string, first, last int64) {
	t.Helper()
	require.NoError(t, recordVersion(db, &FileVersion{FileID: fileID, Signature: []byte(content), Size: int64(len(content)),
		Mode: 0o640, MtimeNS: 50, FirstArchivedAtNS: &first, LastArchivedAtNS: &last}))
}

func annotateTestFile(t *testing.T, lib *Library, file *File, note string, tags ...string) {
	t.Helper()
	require.NoError(t, lib.EditFileMetadata(context.Background(), []int64{file.ID}, FileMetadataEdit{Note: &note, AddTags: tags}))
}

type copyTestRun struct {
	results           []treeops.Result
	unsaved, existing int64
}

// copyTestFiles runs one Copy request through the shared engine, as the Files service does.
func copyTestFiles(ctx context.Context, t *testing.T, lib *Library, destination *File, settled func(), sources ...*File) (*copyTestRun, error) {
	t.Helper()
	temporary, err := resource.OpenTemporaryDB(t.TempDir(), "copy-test-")
	require.NoError(t, err)
	defer func() { require.NoError(t, temporary.Close()) }()
	engine, err := treeops.New(ctx, temporary.DB, lib.FileTree(), treeops.Options{})
	require.NoError(t, err)
	request := treeops.Request{Kind: treeops.Copy, Destination: strconv.FormatInt(destination.ID, 10)}
	for _, source := range sources {
		request.Sources = append(request.Sources, strconv.FormatInt(source.ID, 10))
	}
	require.NoError(t, engine.Prepare(ctx, request))

	run := new(copyTestRun)
	run.unsaved, run.existing, err = engine.Skipped(ctx)
	require.NoError(t, err)
	err = engine.Run(ctx, func(result treeops.Result) error {
		run.results = append(run.results, result)
		if settled != nil {
			settled()
		}
		return nil
	})
	return run, err
}

func requireCopied(t *testing.T, lib *Library, destination *File, sources ...*File) *copyTestRun {
	t.Helper()
	run, err := copyTestFiles(context.Background(), t, lib, destination, nil, sources...)
	require.NoError(t, err)
	for _, result := range run.results {
		require.Equal(t, treeops.Succeeded, result.Outcome, result.Error)
	}
	return run
}

// testSubtree states everything a copy gives each entry below a directory, by relative path.
func testSubtree(t *testing.T, db *gorm.DB, lib *Library, root *File) map[string]string {
	t.Helper()
	ctx := context.Background()
	entries := map[string]string{}
	var walk func(parent int64, prefix string)
	walk = func(parent int64, prefix string) {
		var rows []*fileRow
		require.NoError(t, db.Where("parent_id = ?", parent).Order("name").Find(&rows).Error)
		for _, row := range rows {
			tags, err := lib.MGetFileTags(ctx, row.ID)
			require.NoError(t, err)
			value := fmt.Sprintf("note=%q tags=%v", row.Note, tags[row.ID])
			if row.Kind == entity.FileKind_FILE_KIND_REGULAR {
				version, err := lib.LatestFileVersion(ctx, row.ID)
				require.NoError(t, err)
				value += fmt.Sprintf(" content=%s size=%d mode=%o mtime=%d first=%d last=%d", version.Signature,
					version.Size, version.Mode, version.MtimeNS, *version.FirstArchivedAtNS, *version.LastArchivedAtNS)
			}
			entries[prefix+row.Name] = value
			walk(row.ID, prefix+row.Name+"/")
		}
	}
	walk(root.ID, "")
	return entries
}

func testChild(t *testing.T, lib *Library, parent *File, name string) *File {
	t.Helper()
	file, err := lib.GetByPath(context.Background(), parent.ID, name)
	require.NoError(t, err)
	require.NotNil(t, file, name)
	return file
}

func TestCopyFileTakesSavedVersionAndAnnotations(t *testing.T) {
	db, lib := newTestLibrary(t)
	ctx := context.Background()
	source := copyTestFile(t, db, Root, "report.txt", "old")
	saveTestVersion(t, db, source.ID, "current", 300, 400)
	annotateTestFile(t, lib, source, "keep", "work", "draft")
	require.NoError(t, db.Create(&FileLocation{FileID: source.ID, LocationID: 1, Path: "report.txt", Signature: []byte("unsaved")}).Error)
	destination := copyTestDir(t, db, Root, "other")

	run := requireCopied(t, lib, destination, source)
	require.Len(t, run.results, 1)
	copied := testChild(t, lib, destination, "report.txt")
	require.NotEqual(t, source.ID, copied.ID)
	require.Equal(t, copied.ID, run.results[0].FileID)
	require.Equal(t, "keep", copied.Note)
	tags, err := lib.MGetFileTags(ctx, copied.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"draft", "work"}, tags[copied.ID])

	// Only the most recently saved version is taken, with its save dates, and no original.
	versions, _, err := lib.ListFileVersions(ctx, copied.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, []byte("current"), versions[0].Signature)
	require.EqualValues(t, 300, *versions[0].FirstArchivedAtNS)
	require.EqualValues(t, 400, *versions[0].LastArchivedAtNS)
	var originals int64
	require.NoError(t, db.Model(&FileLocation{}).Where("file_id = ?", copied.ID).Count(&originals).Error)
	require.Zero(t, originals)
}

func TestCopyDirectoryTreeMergesAndNumbers(t *testing.T) {
	db, lib := newTestLibrary(t)
	source := copyTestDir(t, db, Root, "project")
	annotateTestFile(t, lib, source, "source note", "a")
	sub := copyTestDir(t, db, source, "sub")
	copyTestDir(t, db, source, "empty")
	annotateTestFile(t, lib, copyTestFile(t, db, sub, "deep.txt", "deep"), "deep note", "d")
	copyTestFile(t, db, source, "same.txt", "same")
	copyTestFile(t, db, source, "taken.txt", "mine")
	copyTestFile(t, db, source, "draft.txt", "")
	copyTestFile(t, db, sub, "other-draft.txt", "")

	// The destination already has a same-name directory with a matching and a differing File.
	destination := copyTestDir(t, db, Root, "backup")
	existing := copyTestDir(t, db, destination, "project")
	annotateTestFile(t, lib, existing, "kept note", "b")
	copyTestFile(t, db, existing, "same.txt", "same")
	copyTestFile(t, db, existing, "taken.txt", "theirs")

	run := requireCopied(t, lib, destination, source)
	require.EqualValues(t, 2, run.unsaved)
	require.EqualValues(t, 1, run.existing)
	const dates = " size=4 mode=640 mtime=50 first=100 last=200"
	want := map[string]string{
		"project":              `note="kept note\n\nsource note" tags=[a b]`,
		"project/empty":        `note="" tags=[]`,
		"project/sub":          `note="" tags=[]`,
		"project/sub/deep.txt": `note="deep note" tags=[d] content=deep` + dates,
		"project/same.txt":     `note="" tags=[] content=same` + dates,
		"project/taken.txt":    `note="" tags=[] content=theirs size=6 mode=640 mtime=50 first=100 last=200`,
		"project/taken.1.txt":  `note="" tags=[] content=mine` + dates,
	}
	require.Equal(t, want, testSubtree(t, db, lib, destination))

	// Repeating it adds nothing, and appends no Note again.
	repeated := requireCopied(t, lib, destination, source)
	require.EqualValues(t, 3, repeated.existing)
	require.Equal(t, want, testSubtree(t, db, lib, destination))

	// A directory copied beside itself takes a numbered name, as does a File.
	requireCopied(t, lib, Root, source)
	copied := testChild(t, lib, Root, "project.1")
	require.Len(t, testSubtree(t, db, lib, copied), 5)
	requireCopied(t, lib, source, testChild(t, lib, source, "same.txt"))
	testChild(t, lib, source, "same.1.txt")
}

func TestCopySelectedDirectoriesOfOneNameMerge(t *testing.T) {
	db, lib := newTestLibrary(t)
	first := copyTestDir(t, db, copyTestDir(t, db, Root, "one"), "shared")
	second := copyTestDir(t, db, copyTestDir(t, db, Root, "two"), "shared")
	copyTestFile(t, db, first, "a.txt", "aaaa")
	copyTestFile(t, db, first, "b.txt", "bbbb")
	copyTestFile(t, db, second, "a.txt", "aaaa")
	copyTestFile(t, db, second, "b.txt", "cccc")
	destination := copyTestDir(t, db, Root, "into")

	run := requireCopied(t, lib, destination, first, second)
	require.Zero(t, run.existing)
	want := testSubtree(t, db, lib, destination)
	require.ElementsMatch(t, []string{"shared", "shared/a.txt", "shared/a.1.txt", "shared/b.txt", "shared/b.1.txt"}, mapKeys(want))
	requireCopied(t, lib, destination, first, second)
	require.Equal(t, want, testSubtree(t, db, lib, destination))
}

func TestCopyNeverLeavesOutEqualFilesOfOneRun(t *testing.T) {
	// Two selected Files with one name and one content give two copies.
	db, lib := newTestLibrary(t)
	first := copyTestFile(t, db, copyTestDir(t, db, Root, "one"), "a.txt", "same")
	second := copyTestFile(t, db, copyTestDir(t, db, Root, "two"), "a.txt", "same")
	destination := copyTestDir(t, db, Root, "into")
	requireCopied(t, lib, destination, first, second)
	want := testSubtree(t, db, lib, destination)
	require.ElementsMatch(t, []string{"a.txt", "a.1.txt"}, mapKeys(want))
	require.EqualValues(t, 2, requireCopied(t, lib, destination, first, second).existing)
	require.Equal(t, want, testSubtree(t, db, lib, destination))

	// A folder holding both numbered forms arrives with both, even where its first name is taken.
	folder := copyTestDir(t, db, Root, "folder")
	copyTestFile(t, db, folder, "a.txt", "same")
	copyTestFile(t, db, folder, "a.1.txt", "same")
	for _, taken := range []string{"", "theirs"} {
		into := copyTestDir(t, db, Root, "into "+taken)
		held := 0
		if taken != "" {
			copyTestFile(t, db, copyTestDir(t, db, into, "folder"), "a.txt", taken)
			held = 1
		}
		requireCopied(t, lib, into, folder)
		copied := testSubtree(t, db, lib, into)
		require.Len(t, copied, 3+held)
		require.EqualValues(t, 2, requireCopied(t, lib, into, folder).existing)
		require.Equal(t, copied, testSubtree(t, db, lib, into))
	}
}

func TestCopyRefusesAFolderTakingTheTrashName(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	_, err := lib.newTrash(ctx, db)
	require.NoError(t, err)
	folder := copyTestDir(t, db, copyTestDir(t, db, Root, "holds"), TrashName)
	annotateTestFile(t, lib, folder, "mine", "tag")

	run, err := copyTestFiles(ctx, t, lib, Root, nil, folder)
	require.NoError(t, err)
	require.Len(t, run.results, 1)
	require.Equal(t, treeops.Failed, run.results[0].Outcome)
	require.Contains(t, run.results[0].Error, "is reserved for Trash")
	trash, err := lib.GetFile(ctx, TrashFileID)
	require.NoError(t, err)
	require.Empty(t, trash.Note)
}

func mapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

func TestCopyIsIndependentOfItsSource(t *testing.T) {
	db, lib := newTestLibrary(t)
	ctx := context.Background()
	source := copyTestFile(t, db, Root, "file.txt", "data")
	annotateTestFile(t, lib, source, "note", "tag")
	destination := copyTestDir(t, db, Root, "other")
	requireCopied(t, lib, destination, source)
	copied := testChild(t, lib, destination, "file.txt")
	before := testSubtree(t, db, lib, destination)

	// Renaming, annotating, saving a new version of and removing the source leave the copy alone.
	source.Name = "renamed.txt"
	require.NoError(t, lib.SaveFile(ctx, source))
	annotateTestFile(t, lib, source, "changed", "another")
	saveTestVersion(t, db, source.ID, "newer", 900, 900)
	_, err := lib.RemoveFileVersion(ctx, source.ID, latestTestVersionID(t, lib, source.ID), false)
	require.NoError(t, err)
	require.Equal(t, before, testSubtree(t, db, lib, destination))
	require.NoError(t, lib.FileTree().Purge(ctx, []treeops.Node{{FileID: source.ID}}))
	require.Equal(t, before, testSubtree(t, db, lib, destination))

	// And the other way round: removing the copy permanently leaves a second copy alone.
	second := copyTestDir(t, db, Root, "second")
	requireCopied(t, lib, second, copied)
	require.NoError(t, lib.FileTree().Purge(ctx, []treeops.Node{{FileID: copied.ID}}))
	require.Equal(t, before, testSubtree(t, db, lib, second))
}

func latestTestVersionID(t *testing.T, lib *Library, fileID int64) int64 {
	t.Helper()
	version, err := lib.LatestFileVersion(context.Background(), fileID)
	require.NoError(t, err)
	return version.ID
}

func TestCopyRefusesADirectoryIntoItself(t *testing.T) {
	db, lib := newTestLibrary(t)
	source := copyTestDir(t, db, Root, "dir")
	below := copyTestDir(t, db, copyTestDir(t, db, source, "a"), "b")
	copyTestFile(t, db, source, "file.txt", "data")
	before := testSubtree(t, db, lib, Root)

	for _, destination := range []*File{source, below} {
		run, err := copyTestFiles(context.Background(), t, lib, destination, nil, source)
		require.NoError(t, err)
		require.Len(t, run.results, 1)
		require.Equal(t, treeops.Failed, run.results[0].Outcome)
		require.Contains(t, run.results[0].Error, "cannot copy a directory into itself")
		require.Equal(t, before, testSubtree(t, db, lib, Root))
	}
}

func TestCopyInterruptedAndRepeatedEqualsOneCopy(t *testing.T) {
	db, lib := newTestLibrary(t)
	source := copyTestDir(t, db, Root, "big")
	annotateTestFile(t, lib, source, "big note", "big")
	for index := range treeops.CopyBatch*2 + 10 {
		copyTestFile(t, db, source, fmt.Sprintf("%05d.bin", index), strconv.Itoa(index))
	}
	sub := copyTestDir(t, db, source, "sub")
	copyTestFile(t, db, sub, "deep.txt", "deep")
	whole, broken := copyTestDir(t, db, Root, "whole"), copyTestDir(t, db, Root, "broken")
	for _, destination := range []*File{whole, broken} {
		existing := copyTestDir(t, db, destination, "big")
		copyTestFile(t, db, existing, "00000.bin", "another")
		copyTestFile(t, db, existing, "02000.bin", "2000")
	}
	requireCopied(t, lib, whole, source)

	// Shutdown after the first batch leaves a valid part of the copy.
	ctx, cancel := context.WithCancel(context.Background())
	_, err := copyTestFiles(ctx, t, lib, broken, cancel, source)
	require.ErrorIs(t, err, context.Canceled)
	partial := testSubtree(t, db, lib, broken)
	require.Greater(t, len(partial), 3)
	require.Less(t, len(partial), treeops.CopyBatch*2)

	run := requireCopied(t, lib, broken, source)
	require.EqualValues(t, treeops.CopyBatch, run.existing)
	require.Equal(t, testSubtree(t, db, lib, whole), testSubtree(t, db, lib, broken))
}

func TestCopySurvivesBackupAndImport(t *testing.T) {
	db, lib := newTestLibrary(t)
	ctx := context.Background()
	source := copyTestDir(t, db, Root, "dir")
	annotateTestFile(t, lib, copyTestFile(t, db, source, "file.txt", strings.Repeat("s", 16)), "note", "tag")
	destination := copyTestDir(t, db, Root, "copies")
	requireCopied(t, lib, destination, source)

	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE}))
	restoredDB, restored := newTestLibrary(t)
	require.NoError(t, restored.Import(ctx, bytes.NewReader(backup.Bytes()), false))
	require.Equal(t, testSubtree(t, db, lib, Root), testSubtree(t, restoredDB, restored, Root))
	require.Len(t, testSubtree(t, restoredDB, restored, Root), 5)
}
