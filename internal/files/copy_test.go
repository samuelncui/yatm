package files

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func savedFile(t *testing.T, f *fixture, parent int64, name string) *library.File {
	t.Helper()
	file := &library.File{ParentID: parent, Name: name, Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(context.Background(), file))
	require.NoError(t, f.libDB.Create(&library.FileVersion{FileID: file.ID, Signature: []byte(name)}).Error)
	return file
}

func copyRequest(destination int64, sources ...int64) *entity.CopyFilesRequest {
	request := &entity.CopyFilesRequest{Destination: libraryRef(destination)}
	for _, id := range sources {
		request.Sources = append(request.Sources, libraryRef(id))
	}
	return request
}

func runCopy(f *fixture, request *entity.CopyFilesRequest) (*operationStream, error) {
	stream := &operationStream{ctx: context.Background()}
	return stream, Copy(f.exe, request, stream)
}

func TestCopyRefusesFilesWithoutASavedVersionAndCountsThemInFolders(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	folder, err := f.exe.Lib().MkdirAll(ctx, 0, "folder", 0o755)
	require.NoError(t, err)
	saved := savedFile(t, f, folder.ID, "saved.txt")
	unsaved := &library.File{ParentID: folder.ID, Name: "draft.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, unsaved))
	destination, err := f.exe.Lib().MkdirAll(ctx, 0, "destination", 0o755)
	require.NoError(t, err)

	// The listing does not offer Copy, and selecting it refuses the whole request.
	require.NotContains(t, LibraryOperations(unsaved, false, false), entity.FileOperationKind_FILE_OPERATION_KIND_COPY)
	require.Contains(t, LibraryOperations(saved, false, true), entity.FileOperationKind_FILE_OPERATION_KIND_COPY)
	later := &library.File{ParentID: folder.ID, Name: "later.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.exe.Lib().SaveFile(ctx, later))
	_, err = runCopy(f, copyRequest(destination.ID, later.ID, saved.ID, unsaved.ID))
	require.ErrorIs(t, err, ErrNoSavedVersion)
	require.ErrorContains(t, err, `name="draft.txt"`)
	require.NoError(t, f.libDB.Delete(library.ModelFile, later.ID).Error)
	copied, err := f.exe.Lib().GetByPath(ctx, destination.ID, "saved.txt")
	require.NoError(t, err)
	require.Nil(t, copied)

	// A dry run reports the plan and changes nothing; the run leaves the File out and counts it.
	dryRun := copyRequest(destination.ID, folder.ID)
	dryRun.Dryrun = true
	stream, err := runCopy(f, dryRun)
	require.NoError(t, err)
	require.EqualValues(t, 2, stream.summary().TotalItemCount)
	require.EqualValues(t, 1, stream.summary().UnsavedCount)
	require.Equal(t, "destination/folder", stream.updates[1].Entry.TargetPath)
	missing, err := f.exe.Lib().GetByPath(ctx, destination.ID, "folder")
	require.NoError(t, err)
	require.Nil(t, missing)

	stream, err = runCopy(f, copyRequest(destination.ID, folder.ID))
	require.NoError(t, err)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	require.EqualValues(t, 1, stream.summary().UnsavedCount)
	missing, err = f.exe.Lib().GetByPath(ctx, destination.ID, "folder/draft.txt")
	require.NoError(t, err)
	require.Nil(t, missing)

	// Repeating it finds everything there.
	stream, err = runCopy(f, copyRequest(destination.ID, folder.ID))
	require.NoError(t, err)
	require.EqualValues(t, 1, stream.summary().ExistingCount)
	require.True(t, stream.summary().Completed)
}

func TestCopyRefusesTrashAndLocations(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	file := savedFile(t, f, 0, "kept.txt")
	trashed := savedFile(t, f, 0, "trashed.txt")
	f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE,
		Sources: []*entity.FileOperationRef{libraryRef(trashed.ID)}}, nil)
	parents, err := f.exe.Lib().ReadFileAncestors(ctx, trashed.ID)
	require.NoError(t, err)
	require.EqualValues(t, library.TrashFileID, parents[0].ID)
	container := parents[len(parents)-1].ID
	require.NotContains(t, LibraryOperations(trashed, true, true), entity.FileOperationKind_FILE_OPERATION_KIND_COPY)

	// Neither from the Trash, nor the Trash itself, nor into it.
	for _, refused := range []struct {
		request *entity.CopyFilesRequest
		message string
	}{
		{copyRequest(0, trashed.ID), "operation is not available for this entry"},
		{copyRequest(0, library.TrashFileID), "Trash cannot be copied"},
		{copyRequest(library.TrashFileID, file.ID), "Trash cannot be an operation destination"},
		{copyRequest(container, file.ID), "Trash cannot be an operation destination"},
	} {
		_, err := runCopy(f, refused.request)
		require.ErrorContains(t, err, refused.message)
	}
	named := copyRequest(0, file.ID)
	named.Name = library.TrashName + "/kept.txt"
	stream, err := runCopy(f, named)
	require.NoError(t, err)
	require.EqualValues(t, 1, stream.summary().FailedCount)

	// A Location entry is never copied.
	f.write(t, "disk.txt", "content")
	location := &entity.FileOperationRef{Target: &entity.FileOperationRef_Location{Location: &entity.LocationEntryRef{LocationId: f.location.ID, Path: "disk.txt"}}}
	root := &entity.FileOperationRef{Target: &entity.FileOperationRef_Location{Location: &entity.LocationEntryRef{LocationId: f.location.ID}}}
	_, err = runCopy(f, &entity.CopyFilesRequest{Sources: []*entity.FileOperationRef{location}, Destination: root})
	require.ErrorIs(t, err, ErrCopyLocation)
}
