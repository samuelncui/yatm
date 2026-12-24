package files

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func libraryRef(id int64) *entity.FileOperationRef {
	return &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: id}}
}

func TestLibraryOperationsPreserveOrganizationBoundaries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.write(t, "disk.txt", "unchanged")
	file := f.original(t, "disk.txt")
	version := &library.FileVersion{FileID: file.ID, Signature: []byte("saved")}
	require.NoError(t, f.libDB.Create(version).Error)

	// Nested logical paths and returned identities use the shared request/stream without disk changes.
	mkdir := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR, Destination: libraryRef(0), Name: "archive/nested"}, nil)
	require.EqualValues(t, 2, mkdir.summary().SucceededCount)
	dirID := mkdir.updates[2].Entry.GetFileId()
	require.NotZero(t, dirID)
	move := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID)}, Destination: libraryRef(dirID), Name: "renamed.txt"}, nil)
	require.EqualValues(t, 1, move.summary().SucceededCount)
	stored, err := f.exe.Lib().GetByPath(ctx, 0, "archive/nested/renamed.txt")
	require.NoError(t, err)
	require.Equal(t, file.ID, stored.ID)
	require.Equal(t, file.Note, stored.Note)
	require.FileExists(t, filepath.Join(f.root, "disk.txt"))

	// Library removal uses Trash and preserves the original, saved version and metadata.
	f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID), libraryRef(file.ID)}}, nil)
	parents, err := f.exe.Lib().ReadFileAncestors(ctx, file.ID)
	require.NoError(t, err)
	require.EqualValues(t, library.TrashFileID, parents[0].ID)
	original, err := readOriginal(ctx, f.exe.Lib(), file.ID)
	require.NoError(t, err)
	require.Equal(t, "disk.txt", original.Path)
	require.NoError(t, f.libDB.First(new(library.FileVersion), version.ID).Error)
}

func TestLibraryMoveNestedNameAndDescendantRefusal(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	file := &library.File{Name: "old.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, file))
	stream := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID)}, Destination: libraryRef(0), Name: "archive/new.txt"}, nil)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	stored, err := f.exe.Lib().GetByPath(ctx, 0, "archive/new.txt")
	require.NoError(t, err)
	require.Equal(t, file.ID, stored.ID)

	// A nested self-move is refused while planning, before any intermediate directory exists.
	dir, err := f.exe.Lib().MkdirAll(ctx, 0, "parent", fs.ModePerm)
	require.NoError(t, err)
	stream = f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{libraryRef(dir.ID)}, Destination: libraryRef(0), Name: "parent/new/renamed"}, nil)
	require.EqualValues(t, 1, stream.summary().FailedCount)
	uncommitted, err := f.exe.Lib().GetByPath(ctx, 0, "parent/new")
	require.NoError(t, err)
	require.Nil(t, uncommitted)
}

func TestLibraryMkdirRetainsExistingPathRules(t *testing.T) {
	f := setup(t)
	// MkdirAll owns logical path validation, including trailing separators and current-directory lookup.
	stream := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR,
		Destination: libraryRef(0), Name: "nested/folder/"}, nil)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	id := stream.updates[2].Entry.GetFileId()
	require.NotZero(t, id)
	stream = f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR,
		Destination: libraryRef(id), Name: "."}, nil)
	require.EqualValues(t, 1, stream.summary().SucceededCount)
	require.Equal(t, id, stream.updates[1].Entry.GetFileId())
}

func TestLibraryMovePreservesMetadataEditedAfterPreparation(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	file := &library.File{Name: "old.txt", Kind: entity.FileKind_FILE_KIND_REGULAR, Note: "old note"}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, file))

	// Streaming can delay execution after preparation; moving must not save an old Note snapshot.
	stream := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		Sources: []*entity.FileOperationRef{libraryRef(file.ID)}, Destination: libraryRef(0), Name: "new.txt"}, func() {
		require.NoError(t, f.libDB.Model(library.ModelFile).Where("id = ?", file.ID).Update("note", "edited while preparing").Error)
	})
	require.EqualValues(t, 1, stream.summary().SucceededCount)
	stored, err := f.exe.Lib().GetFile(ctx, file.ID)
	require.NoError(t, err)
	require.Equal(t, "new.txt", stored.Name)
	require.Equal(t, "edited while preparing", stored.Note)
}

func TestLibraryOverlappingSelectionAndDirectoryMerge(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	source, err := f.exe.Lib().MkdirAll(ctx, 0, "from/folder", fs.ModePerm)
	require.NoError(t, err)
	child, err := f.exe.Lib().MkdirAll(ctx, source.ID, "child", fs.ModePerm)
	require.NoError(t, err)
	target, err := f.exe.Lib().MkdirAll(ctx, 0, "to", fs.ModePerm)
	require.NoError(t, err)
	existing, err := f.exe.Lib().MkdirAll(ctx, target.ID, "folder", fs.ModePerm)
	require.NoError(t, err)

	// The selected parent owns its descendants; Library's existing directory merge remains intact.
	stream := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		Sources: []*entity.FileOperationRef{libraryRef(child.ID), libraryRef(source.ID)}, Destination: libraryRef(target.ID)}, nil)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	require.Equal(t, existing.ID, stream.updates[2].Entry.GetFileId())
	stored, err := f.exe.Lib().GetFile(ctx, child.ID)
	require.NoError(t, err)
	require.Equal(t, existing.ID, stored.ParentID)
}

func TestSharedOperationRejectsInvalidSelectionsBeforeMutation(t *testing.T) {
	f := setup(t)
	f.write(t, "physical.txt", "must remain")
	file := f.original(t, "physical.txt")
	for _, spec := range []*entity.FileOperationSpec{
		nil,
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{nil}},
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{{}}},
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID), f.ref(t, "physical.txt")}},
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID), libraryRef(999999)}},
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, Sources: []*entity.FileOperationRef{libraryRef(0)}},
		{Kind: entity.FileOperationKind(99), Sources: []*entity.FileOperationRef{libraryRef(file.ID)}, Destination: libraryRef(0)},
		{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{libraryRef(file.ID)}, Destination: libraryRef(file.ID)},
	} {
		stream := &operationStream{ctx: context.Background()}
		err := (&service{exe: f.exe}).executeRequest(&operationRequest{Spec: spec}, stream)
		require.Error(t, err)
		require.Empty(t, stream.updates)
		stored, err := f.exe.Lib().GetFile(context.Background(), file.ID)
		require.NoError(t, err)
		require.Equal(t, file.ParentID, stored.ParentID)
		require.FileExists(t, filepath.Join(f.root, "physical.txt"))
	}
}

// move runs a Library Move through the public request, with or without merge_files.
func (f *fixture) move(t *testing.T, sources []*entity.FileOperationRef, destination *entity.FileOperationRef,
	dryRun, merge bool) *operationStream {
	t.Helper()
	stream := &operationStream{ctx: context.Background()}
	request := &entity.MoveFilesRequest{Sources: sources, Destination: destination, Dryrun: dryRun, MergeFiles: merge}
	require.NoError(t, Move(f.exe, request, stream))
	require.True(t, stream.summary().GetCompleted())
	return stream
}

// entryTargets maps each reported entry's source path to its target path.
func entryTargets(stream *operationStream) map[string]string {
	targets := make(map[string]string)
	for _, update := range stream.updates {
		if update.Entry != nil {
			targets[update.Entry.SourcePath] = update.Entry.TargetPath
		}
	}
	return targets
}

func TestLibraryMoveMergeFilesCombinesEachFileIntoTheFileAtItsName(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.exe.Lib()
	tree := organizationFixture{f: f, logical: true}

	// Library Files carry an optional Note and saved version, originals and tracking keys.
	file := func(name, note string, signature string, savedAt int64) int64 {
		t.Helper()
		id := tree.file(t, name).GetFileId()
		if note != "" {
			require.NoError(t, lib.EditFileMetadata(ctx, []int64{id}, library.FileMetadataEdit{Note: &note}))
		}
		if signature != "" {
			version := &library.FileVersion{FileID: id, Signature: []byte(signature), FirstArchivedAtNS: &savedAt}
			require.NoError(t, f.libDB.Create(version).Error)
		}
		return id
	}
	original := func(id int64, path string) {
		t.Helper()
		require.NoError(t, f.libDB.Create(&library.FileLocation{FileID: id, LocationID: f.location.ID, Path: path}).Error)
	}
	tracking := func(id int64, value string) {
		t.Helper()
		key := &library.FileTrackingKey{FileID: id, Kind: library.TrackingNative, Scope: "fs", KeyValue: []byte(value)}
		require.NoError(t, f.libDB.Create(key).Error)
	}

	// Equal content with an original merges into a File without one that kept a missing original's key.
	sameSource, sameTarget := file("from/same.txt", "source note", "same", 10), file("to/same.txt", "target note", "same", 20)
	require.NoError(t, lib.EditFileMetadata(ctx, []int64{sameSource}, library.FileMetadataEdit{AddTags: []string{"source"}}))
	require.NoError(t, lib.EditFileMetadata(ctx, []int64{sameTarget}, library.FileMetadataEdit{AddTags: []string{"target"}}))
	original(sameSource, "same.txt")
	tracking(sameSource, "moved")
	tracking(sameTarget, "missing")

	// Differing content becomes a version; a same-named folder merges the files inside it.
	diffSource, diffTarget := file("from/diff.txt", "", "new", 30), file("to/diff.txt", "", "old", 40)
	innerSource, innerTarget := file("from/folder/inner.txt", "", "inner new", 50), file("to/folder/inner.txt", "", "inner old", 60)

	// Two originals, a name another source merges into and a directory keep numbered names.
	bothSource, bothTarget := file("from/both.txt", "", "", 0), file("to/both.txt", "", "", 0)
	original(bothSource, "both-source.txt")
	original(bothTarget, "both-target.txt")
	twin := file("other/same.txt", "", "twin", 70)
	kind := file("from/d.txt", "", "", 0)
	tree.dir(t, "to/d.txt")

	// One request moves every source into to.
	sources := []*entity.FileOperationRef{libraryRef(sameSource), libraryRef(diffSource), tree.ref(t, "from/folder"),
		libraryRef(bothSource), libraryRef(twin), libraryRef(kind)}
	destination := tree.ref(t, "to")
	before, err := lib.GetLocation(ctx, f.location.ID)
	require.NoError(t, err)

	// A dry run reports the merge as the existing File's path and changes nothing; without
	// merge_files the same plan takes numbered names.
	require.Equal(t, map[string]string{"from/same.txt": "to/same.txt", "from/diff.txt": "to/diff.txt", "from/folder": "to/folder",
		"from/both.txt": "to/both.1.txt", "other/same.txt": "to/same.1.txt", "from/d.txt": "to/d.1.txt"},
		entryTargets(f.move(t, sources, destination, true, true)))
	require.Equal(t, map[string]string{"from/same.txt": "to/same.1.txt", "from/diff.txt": "to/diff.1.txt",
		"from/folder": "to/folder", "from/both.txt": "to/both.1.txt", "other/same.txt": "to/same.2.txt", "from/d.txt": "to/d.1.txt"},
		entryTargets(f.move(t, sources, destination, true, false)))
	for _, name := range []string{
		"from/same.txt", "from/diff.txt", "from/folder/inner.txt", "from/both.txt", "other/same.txt", "from/d.txt",
	} {
		tree.exists(t, name, true)
	}

	// The merge reports the target path and File; each merged source is gone, not in Trash.
	stream := f.move(t, sources, destination, false, true)
	require.EqualValues(t, 7, stream.summary().SucceededCount)
	require.Zero(t, stream.summary().FailedCount)
	for _, update := range stream.updates {
		if update.Entry.GetSourcePath() == "from/same.txt" {
			require.Equal(t, "to/same.txt", update.Entry.TargetPath)
			require.Equal(t, sameTarget, update.Entry.GetFileId())
		}
	}
	var remaining int64
	require.NoError(t, f.libDB.Model(library.ModelFile).Where("id IN ? OR parent_id = ?",
		[]int64{sameSource, diffSource, innerSource}, library.TrashFileID).Count(&remaining).Error)
	require.Zero(t, remaining)
	for name, want := range map[string]bool{
		"from/folder": false, "to/both.1.txt": true, "to/same.1.txt": true, "to/d.1.txt": true, "to/diff.1.txt": false,
	} {
		tree.exists(t, name, want)
	}

	// Versions combine by signature, equal content keeping both save dates.
	signatures := func(id int64) []string {
		t.Helper()
		var values [][]byte
		require.NoError(t, f.libDB.Model(&library.FileVersion{}).Where("file_id = ?", id).Order("signature").
			Pluck("signature", &values).Error)
		names := make([]string, 0, len(values))
		for _, value := range values {
			names = append(names, string(value))
		}
		return names
	}
	require.Equal(t, []string{"same"}, signatures(sameTarget))
	require.Equal(t, []string{"new", "old"}, signatures(diffTarget))
	require.Equal(t, []string{"inner new", "inner old"}, signatures(innerTarget))
	var dates []int64
	require.NoError(t, f.libDB.Model(&library.FileVersionArchive{}).
		Where("version_id IN (?)", f.libDB.Model(&library.FileVersion{}).Select("id").Where("file_id = ?", sameTarget)).
		Order("archived_at_ns").Pluck("archived_at_ns", &dates).Error)
	require.Equal(t, []int64{10, 20}, dates)

	// Tags and Note join, and the only original moves over with its tracking key.
	stored, err := lib.GetFile(ctx, sameTarget)
	require.NoError(t, err)
	require.Equal(t, "target note\n\nsource note", stored.Note)
	tags, err := lib.MGetFileTags(ctx, sameTarget)
	require.NoError(t, err)
	require.Equal(t, []string{"source", "target"}, tags[sameTarget])
	moved, err := readOriginal(ctx, lib, sameTarget)
	require.NoError(t, err)
	require.Equal(t, "same.txt", moved.Path)
	keys, err := lib.ReadFileTrackingKeys(ctx, []int64{sameTarget})
	require.NoError(t, err)
	require.Len(t, keys[sameTarget], 1)
	require.Equal(t, []byte("moved"), keys[sameTarget][0].KeyValue)
	after, err := lib.GetLocation(ctx, f.location.ID)
	require.NoError(t, err)
	require.Greater(t, after.Revision, before.Revision)

	// Files that both have an original keep their own.
	for id, path := range map[int64]string{bothSource: "both-source.txt", bothTarget: "both-target.txt"} {
		kept, err := readOriginal(ctx, lib, id)
		require.NoError(t, err)
		require.Equal(t, path, kept.Path)
	}
}

func TestLibraryMoveMergeFilesNeverMergesIntoASelectedSource(t *testing.T) {
	// A File the request itself selects is no merge target: the file aimed at its name takes a
	// numbered name, as in an ordinary move, whatever the order of the sources.
	fileID := func(t *testing.T, tree organizationFixture, name string) int64 {
		t.Helper()
		file, err := tree.f.exe.Lib().GetByPath(context.Background(), 0, name)
		require.NoError(t, err)
		require.NotNil(t, file, name)
		return file.ID
	}

	t.Run("target moved by an earlier source", func(t *testing.T) {
		tree := organizationFixture{f: setup(t), logical: true}
		leaving, arriving := tree.file(t, "to/dir/x.txt"), tree.file(t, "from/dir/x.txt")
		stream := tree.f.move(t, []*entity.FileOperationRef{leaving, tree.ref(t, "from/dir")}, tree.ref(t, "to"), false, true)
		require.Zero(t, stream.summary().FailedCount)
		require.Equal(t, map[string]string{"to/dir/x.txt": "to/x.txt", "from/dir/x.txt": "to/dir/x.1.txt", "from/dir": "to/dir"},
			entryTargets(stream))
		require.Equal(t, leaving.GetFileId(), fileID(t, tree, "to/x.txt"))
		require.Equal(t, arriving.GetFileId(), fileID(t, tree, "to/dir/x.1.txt"))
		tree.exists(t, "to/dir/x.txt", false)
		tree.exists(t, "from/dir", false)
	})

	for _, targetFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("target selected, first=%t", targetFirst), func(t *testing.T) {
			tree := organizationFixture{f: setup(t), logical: true}
			source, target := tree.file(t, "from/same.txt"), tree.file(t, "to/same.txt")
			sources := []*entity.FileOperationRef{source, target}
			if targetFirst {
				sources = []*entity.FileOperationRef{target, source}
			}
			stream := tree.f.move(t, sources, tree.ref(t, "to"), false, true)
			require.Zero(t, stream.summary().FailedCount)
			require.Equal(t, map[string]string{"from/same.txt": "to/same.1.txt", "to/same.txt": "to/same.txt"}, entryTargets(stream))
			require.Equal(t, source.GetFileId(), fileID(t, tree, "to/same.1.txt"))
			require.Equal(t, target.GetFileId(), fileID(t, tree, "to/same.txt"))
		})
	}
}

func TestMoveNeverMergesIntoADirectoryThatMovesAway(t *testing.T) {
	// A selected directory the request moves elsewhere is no merge target for another root: the
	// directory aimed at its name takes a numbered name, in the Library with or without merge_files
	// and in a Location.
	for _, test := range []struct {
		name           string
		logical, merge bool
	}{{"Library", true, false}, {"Library merge_files", true, true}, {"Location", false, false}} {
		t.Run(test.name, func(t *testing.T) {
			tree := organizationFixture{f: setup(t), logical: test.logical}
			tree.file(t, "to/p/s/x.txt")
			tree.file(t, "from/p/s/x.txt")
			sources := []*entity.FileOperationRef{tree.ref(t, "to/p/s"), tree.ref(t, "from/p")}
			stream := tree.f.move(t, sources, tree.ref(t, "to"), false, test.merge)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			require.Equal(t, map[string]string{"to/p/s": "to/s", "from/p/s": "to/p/s.1", "from/p": "to/p"}, entryTargets(stream))
			for name, want := range map[string]bool{
				"to/s/x.txt": true, "to/p/s.1/x.txt": true, "to/s/x.1.txt": false, "to/p/s": false, "from/p": false,
			} {
				tree.exists(t, name, want)
			}
		})
	}
}

func TestMoveMergesIntoASelectedDirectoryThatStays(t *testing.T) {
	// A selected directory already in the destination stays in place, so another selected directory
	// of its name merges into it, whatever the order of the sources.
	for _, test := range []struct {
		name           string
		logical, merge bool
	}{{"Library", true, false}, {"Library merge_files", true, true}, {"Location", false, false}} {
		for _, stayingFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, staying first=%t", test.name, stayingFirst), func(t *testing.T) {
				tree := organizationFixture{f: setup(t), logical: test.logical}
				tree.file(t, "to/folder/kept.txt")
				tree.file(t, "from/folder/moved.txt")
				sources := []*entity.FileOperationRef{tree.ref(t, "to/folder"), tree.ref(t, "from/folder")}
				if !stayingFirst {
					sources[0], sources[1] = sources[1], sources[0]
				}
				stream := tree.f.move(t, sources, tree.ref(t, "to"), false, test.merge)
				require.Zero(t, stream.summary().FailedCount)
				require.Zero(t, stream.summary().UnprocessedCount)
				require.Equal(t, map[string]string{"to/folder": "to/folder", "from/folder/moved.txt": "to/folder/moved.txt",
					"from/folder": "to/folder"}, entryTargets(stream))
				for name, want := range map[string]bool{
					"to/folder/kept.txt": true, "to/folder/moved.txt": true, "to/folder.1": false, "from/folder": false,
				} {
					tree.exists(t, name, want)
				}
			})
		}
	}

	// A selected directory inside a selected directory that stays stays with it and is merged into.
	for _, logical := range []bool{true, false} {
		t.Run(fmt.Sprintf("contained, library=%t", logical), func(t *testing.T) {
			tree := organizationFixture{f: setup(t), logical: logical}
			tree.file(t, "to/p/s/kept.txt")
			tree.file(t, "from/p/s/moved.txt")
			sources := []*entity.FileOperationRef{tree.ref(t, "to/p"), tree.ref(t, "to/p/s"), tree.ref(t, "from/p")}
			stream := tree.f.move(t, sources, tree.ref(t, "to"), false, false)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			for name, want := range map[string]bool{
				"to/p/s/kept.txt": true, "to/p/s/moved.txt": true, "to/p/s.1": false, "from/p": false,
			} {
				tree.exists(t, name, want)
			}
		})
	}
}

func TestRenamedDirectoryNeverMergesIntoItself(t *testing.T) {
	// A directory renamed to a name a file holds takes a numbered name. The numbered names reach the
	// directory's own path, which moves away with it and is no merge target.
	for _, logical := range []bool{true, false} {
		t.Run(fmt.Sprintf("library=%t", logical), func(t *testing.T) {
			tree := organizationFixture{f: setup(t), logical: logical}
			tree.file(t, "d/a")
			tree.file(t, "d/a.1/c.txt")
			stream := tree.f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
				Sources: []*entity.FileOperationRef{tree.ref(t, "d/a.1")}, Destination: tree.ref(t, "d"), Name: "a"}, nil)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			require.Equal(t, map[string]string{"d/a.1": "d/a.2"}, entryTargets(stream))
			for name, want := range map[string]bool{"d/a": true, "d/a.2/c.txt": true, "d/a.1": false, "d/a.2/c.1.txt": false} {
				tree.exists(t, name, want)
			}
		})
	}
}

func TestLocationMoveRefusesMergeFiles(t *testing.T) {
	// Physical files never replace one another, so merging is refused before any planning.
	f := setup(t)
	f.write(t, "a.txt", "source")
	f.write(t, "to/a.txt", "target")
	stream := &operationStream{ctx: context.Background()}
	err := Move(f.exe, &entity.MoveFilesRequest{Sources: []*entity.FileOperationRef{f.ref(t, "a.txt")},
		Destination: f.ref(t, "to"), MergeFiles: true}, stream)
	require.ErrorIs(t, err, ErrMergeFilesLocation)
	require.Empty(t, stream.updates)
	require.FileExists(t, filepath.Join(f.root, "a.txt"))
}
