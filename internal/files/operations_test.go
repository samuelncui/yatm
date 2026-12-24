package files

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

const (
	opMove   = entity.FileOperationKind_FILE_OPERATION_KIND_MOVE
	opMkdir  = entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR
	opRemove = entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE
)

// trashedLibraryFile deletes one Library file into Trash and returns its identity.
func trashedLibraryFile(t *testing.T, f *fixture) *library.File {
	t.Helper()
	file := &library.File{Name: "kept.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(context.Background(), file))
	f.execute(t, &entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(file.ID)}}, nil)
	return file
}

func TestLibraryOperationsAgreeWithAdmission(t *testing.T) {
	// A listing offers an operation exactly when admission accepts it, for every kind of entry.
	f := setup(t)
	ctx := context.Background()
	directory, err := f.exe.Lib().MkdirAll(ctx, 0, "docs", 0o755)
	require.NoError(t, err)
	plain := &library.File{ParentID: directory.ID, Name: "plain.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, plain))
	trashed := trashedLibraryFile(t, f)
	ancestors, err := f.exe.Lib().ReadFileAncestors(ctx, trashed.ID)
	require.NoError(t, err)
	require.EqualValues(t, library.TrashFileID, ancestors[0].ID)
	checkpoint := ancestors[1]

	entries := []*library.File{library.Root, directory, plain, ancestors[0], checkpoint, trashed}
	rows, err := f.exe.Lib().ReadFileRows(ctx, []int64{directory.ID, plain.ID, ancestors[0].ID, checkpoint.ID, trashed.ID})
	require.NoError(t, err)
	paths, inTrash, err := f.exe.Lib().ReadFilePlaces(ctx, []*library.File{rows[directory.ID], rows[plain.ID], rows[ancestors[0].ID], rows[checkpoint.ID], rows[trashed.ID]})
	require.NoError(t, err)
	for _, entry := range entries {
		file, path := library.Root, ""
		if entry.ID != 0 {
			file, path = rows[entry.ID], paths[entry.ID]
		}
		offered := LibraryOperations(file, inTrash[entry.ID], false)
		service := &service{exe: f.exe, permanent: inTrash[entry.ID]}
		for _, kind := range []entity.FileOperationKind{opMove, opRemove} {
			if entry.ID == 0 {
				continue
			}
			err := service.admitLibrary(ctx, &entity.FileOperationSpec{Kind: kind, Sources: []*entity.FileOperationRef{libraryRef(entry.ID)}})
			require.Equal(t, slices.Contains(offered, kind), err == nil, "source %q kind %v: %v", path, kind, err)
		}
		err := service.admitLibrary(ctx, &entity.FileOperationSpec{Kind: opMkdir, Destination: libraryRef(entry.ID), Name: "x"})
		require.Equal(t, slices.Contains(offered, opMkdir), err == nil, "destination %q: %v", path, err)
	}

	// Inside Trash an entry offers moving out and permanent deletion; Trash itself offers nothing.
	require.Equal(t, []entity.FileOperationKind{opMove, opRemove}, LibraryOperations(rows[trashed.ID], inTrash[trashed.ID], false))
	require.Empty(t, LibraryOperations(rows[ancestors[0].ID], inTrash[ancestors[0].ID], false))
}

func TestPlainRemoveNeverPurgesWhateverTheTrashIsCalled(t *testing.T) {
	// A Trash record still carrying its old name, as an imported backup leaves it, is Trash by identity.
	f := setup(t)
	ctx := context.Background()
	trashed := trashedLibraryFile(t, f)
	require.NoError(t, f.libDB.Model(library.ModelFile).Where("id = ?", library.TrashFileID).Update("name", ".Trash").Error)
	err := (&service{exe: f.exe}).execute(&entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(trashed.ID)}}, false, &operationStream{ctx: ctx})
	require.ErrorContains(t, err, "deleting from Trash is permanent")
	err = (&service{exe: f.exe}).execute(&entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(trashed.ID)}}, true, &operationStream{ctx: ctx})
	require.ErrorContains(t, err, "deleting from Trash is permanent")
	_, err = f.exe.Lib().GetFile(ctx, trashed.ID)
	require.NoError(t, err)

	// The listing and admission agree here too, and execution refuses a purge nobody asked for.
	file, err := f.exe.Lib().GetFile(ctx, trashed.ID)
	require.NoError(t, err)
	_, inTrash, err := f.exe.Lib().ReadFilePlaces(ctx, []*library.File{file})
	require.NoError(t, err)
	require.True(t, inTrash[trashed.ID])
	stream := &operationStream{ctx: ctx}
	require.NoError(t, (&service{exe: f.exe}).executeTree(&entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(trashed.ID)}}, true, false, stream))
	require.EqualValues(t, 1, stream.summary().FailedCount)
	require.Contains(t, stream.updates[1].Entry.Error, "deleting from Trash is permanent")
	_, err = f.exe.Lib().GetFile(ctx, trashed.ID)
	require.NoError(t, err)
}

func TestLibraryTrashRejectsMkdirAndEntriesMovedIn(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	trashed := trashedLibraryFile(t, f)
	plain := &library.File{Name: "plain.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, plain))
	ancestors, err := f.exe.Lib().ReadFileAncestors(ctx, trashed.ID)
	require.NoError(t, err)
	checkpoint := ancestors[1]

	// Neither Trash nor anything inside it accepts a new directory or an entry moved in.
	for _, destination := range []int64{library.TrashFileID, checkpoint.ID} {
		for _, spec := range []*entity.FileOperationSpec{
			{Kind: opMkdir, Destination: libraryRef(destination), Name: "new"},
			{Kind: opMove, Sources: []*entity.FileOperationRef{libraryRef(plain.ID)}, Destination: libraryRef(destination)},
		} {
			err := (&service{exe: f.exe}).execute(spec, false, &operationStream{ctx: ctx})
			require.ErrorContains(t, err, "Trash cannot be an operation destination")
		}
	}
	stored, err := f.exe.Lib().GetFile(ctx, plain.ID)
	require.NoError(t, err)
	require.Zero(t, stored.ParentID)

	// Spelling the Trash name in the relative name reaches the same rule.
	for _, spec := range []*entity.FileOperationSpec{
		{Kind: opMkdir, Destination: libraryRef(0), Name: library.TrashName + "/new"},
		{Kind: opMove, Sources: []*entity.FileOperationRef{libraryRef(plain.ID)}, Destination: libraryRef(0), Name: library.TrashName + "/plain.txt"},
	} {
		stream := f.execute(t, spec, nil)
		require.EqualValues(t, 1, stream.summary().FailedCount)
		require.Contains(t, stream.updates[1].Entry.Error, "Trash cannot be an operation destination")
	}
	stored, err = f.exe.Lib().GetFile(ctx, plain.ID)
	require.NoError(t, err)
	require.Zero(t, stored.ParentID)

	// Moving out still works.
	out := f.execute(t, &entity.FileOperationSpec{Kind: opMove, Sources: []*entity.FileOperationRef{libraryRef(trashed.ID)}, Destination: libraryRef(0)}, nil)
	require.EqualValues(t, 1, out.summary().SucceededCount)
}

func TestLocationOperationsAgreeWithAdmission(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.write(t, "dir/file.txt", "a")
	f.write(t, "removed.txt", "b")
	removed := f.execute(t, &entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{f.ref(t, "removed.txt")}}, nil)
	content := removed.updates[1].Entry.TargetPath
	f.write(t, ".trash/.yatm-trash", "leftover marker")
	paths := []string{"", "dir", "dir/file.txt", ".trash", filepath.ToSlash(filepath.Dir(content)), content, ".trash/.yatm-trash"}
	for _, relative := range paths {
		ref := f.ref(t, relative)
		info, err := os.Lstat(filepath.Join(f.root, relative))
		require.NoError(t, err)
		offered := LocationOperations(relative, LocationEntryKind(info.Mode()))
		service := &service{exe: f.exe}
		for _, kind := range []entity.FileOperationKind{opMove, opRemove} {
			spec := &entity.FileOperationSpec{Kind: kind, Sources: []*entity.FileOperationRef{ref}}
			if kind == opMove {
				spec.Destination = f.ref(t, "dir")
			}
			_, err := service.validateLocation(ctx, spec)
			require.Equal(t, slices.Contains(offered, kind), err == nil, "source %q kind %v: %v", relative, kind, err)
		}
		if info.IsDir() {
			_, err := service.validateLocation(ctx, &entity.FileOperationSpec{Kind: opMkdir, Destination: ref, Name: "x"})
			require.Equal(t, slices.Contains(offered, opMkdir), err == nil, "destination %q: %v", relative, err)
		}
	}

	// Moving out is the only operation inside Trash; a new directory or a Remove is refused.
	require.Equal(t, []entity.FileOperationKind{opMove}, LocationOperations(content, entity.EntryKind_ENTRY_KIND_FILE))
	for _, spec := range []*entity.FileOperationSpec{
		{Kind: opMkdir, Destination: f.ref(t, ".trash"), Name: "new"},
		{Kind: opMkdir, Destination: f.ref(t, filepath.ToSlash(filepath.Dir(content))), Name: "new"},
		{Kind: opMove, Sources: []*entity.FileOperationRef{f.ref(t, "dir")}, Destination: f.ref(t, ".trash")},
		{Kind: opRemove, Sources: []*entity.FileOperationRef{f.ref(t, content)}},
	} {
		require.Error(t, (&service{exe: f.exe}).execute(spec, false, &operationStream{ctx: ctx}))
	}
	require.DirExists(t, filepath.Join(f.root, "dir"))
	require.FileExists(t, filepath.Join(f.root, content))
}
