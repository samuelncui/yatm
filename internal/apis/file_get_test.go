package apis

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/files"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestFileGetDistinguishesMissingFilesFromVirtualRoot(t *testing.T) {
	// Root zero is the only virtual node; a missing positive ID is not an empty directory.
	api, _, _ := setupLocationAPI(t)
	ctx := context.Background()
	service := &filesService{api: api}
	ref := func(id int64) *entity.FileOperationRef {
		return &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: id}}
	}
	file := &library.File{Name: "existing"}
	require.NoError(t, api.lib.SaveFile(ctx, file))
	root, err := listFiles(t, ctx, service, &entity.ListFilesRequest{Directory: ref(0)})
	require.NoError(t, err)
	require.Len(t, root.Entries, 1)
	require.Nil(t, root.Entries[0].InLibraryTrash, "places are reported only when the reply computed them")
	placed, err := listFiles(t, ctx, service, &entity.ListFilesRequest{Directory: ref(0), Include: []entity.FilesInclude{entity.FilesInclude_FILES_INCLUDE_OPERATIONS}})
	require.NoError(t, err)
	require.NotNil(t, placed.Entries[0].InLibraryTrash)
	require.False(t, placed.Entries[0].GetInLibraryTrash())
	require.Equal(t, file.ID, root.Entries[0].Reference.GetFileId())
	_, err = service.Get(ctx, &entity.GetFileRequest{Reference: ref(file.ID + 1)})
	require.Equal(t, codes.NotFound, status.Code(StatusError(err)))

	// Invalid requests fail at admission instead of panicking or fabricating root data.
	for _, request := range []*entity.GetFileRequest{nil, {Reference: ref(-2)}} {
		_, err := service.Get(ctx, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}

	// Trash is a persisted reserved identity, not a second virtual-root sentinel.
	_, err = service.Get(ctx, &entity.GetFileRequest{Reference: ref(library.TrashFileID)})
	require.Equal(t, codes.NotFound, status.Code(StatusError(err)))
	require.NoError(t, files.Remove(api.exe, &entity.RemoveFilesRequest{Sources: []*entity.FileOperationRef{ref(file.ID)}},
		fileOperationStream{context: ctx, send: func(*entity.FileOperationResult) error { return nil }}))
	trash, err := listFiles(t, ctx, service, &entity.ListFilesRequest{Directory: ref(library.TrashFileID), Include: []entity.FilesInclude{entity.FilesInclude_FILES_INCLUDE_NAVIGATION}})
	require.NoError(t, err)
	require.EqualValues(t, library.TrashFileID, trash.Directory.Reference.GetFileId())
	require.True(t, trash.Directory.GetInLibraryTrash())
	require.Len(t, trash.Entries, 1)
	checkpoint, err := listFiles(t, ctx, service, &entity.ListFilesRequest{Directory: trash.Entries[0].Reference})
	require.NoError(t, err)
	require.Len(t, checkpoint.Entries, 1)
	require.Equal(t, entity.EntryKind_ENTRY_KIND_DIRECTORY, checkpoint.Entries[0].Kind)

	// Delete and Merge retain each File inside its own container beneath the checkpoint.
	container, err := listFiles(t, ctx, service, &entity.ListFilesRequest{Directory: checkpoint.Entries[0].Reference, Include: []entity.FilesInclude{entity.FilesInclude_FILES_INCLUDE_OPERATIONS}})
	require.NoError(t, err)
	require.Len(t, container.Entries, 1)
	require.NotNil(t, container.Entries[0].InLibraryTrash)
	require.True(t, container.Entries[0].GetInLibraryTrash())
	require.Equal(t, file.ID, container.Entries[0].Reference.GetFileId())
	require.Equal(t, file.Name, container.Entries[0].Name)
}

func TestFileGetReportsTheMostRecentlyArchivedVersion(t *testing.T) {
	// The latest version follows the last archive time, not row order, and is absent without one.
	api, _, _, dsn := setupLocationCatalog(t)
	ctx := context.Background()
	service := &filesService{api: api}
	file := &library.File{Name: "versioned"}
	require.NoError(t, api.lib.SaveFile(ctx, file))
	ref := &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: file.ID}}
	reply, err := service.Get(ctx, &entity.GetFileRequest{Reference: ref})
	require.NoError(t, err)
	require.Nil(t, reply.Detail.LatestVersion)

	db := resourcetest.Reopen(t, dsn)
	recent := int64(2_000)
	older := int64(1_000)
	require.NoError(t, db.Create(&library.FileVersion{FileID: file.ID, Signature: []byte("recent"), LastArchivedAtNS: &recent}).Error)
	require.NoError(t, db.Create(&library.FileVersion{FileID: file.ID, Signature: []byte("older"), LastArchivedAtNS: &older}).Error)
	reply, err = service.Get(ctx, &entity.GetFileRequest{Reference: ref})
	require.NoError(t, err)
	require.Equal(t, []byte("recent"), reply.Detail.LatestVersion.GetSignature())
}
