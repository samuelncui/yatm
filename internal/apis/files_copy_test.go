package apis_test

import (
	"context"
	"io"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCopyAPIOffersAndCopiesSavedFiles(t *testing.T) {
	ctx := context.Background()
	fixture := newContentFixture(t)
	files := entity.NewFilesServiceClient(domainConnection(t, fixture.api))
	destination := &library.File{Name: "to", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, fixture.lib.SaveFile(ctx, destination))
	unsaved := &library.File{Name: "draft.txt", Mode: 0o644}
	require.NoError(t, fixture.lib.SaveFile(ctx, unsaved))

	// The listing offers Copy for the folder and not for a File without a saved version.
	offered := map[string]bool{}
	list, err := files.List(ctx, &entity.ListFilesRequest{Directory: fileRef(0), Include: []entity.FilesInclude{entity.FilesInclude_FILES_INCLUDE_OPERATIONS}})
	require.NoError(t, err)
	for {
		reply, err := list.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		for _, entry := range reply.Entries {
			for _, operation := range entry.Operations {
				offered[entry.Name] = offered[entry.Name] || operation == entity.FileOperationKind_FILE_OPERATION_KIND_COPY
			}
		}
	}
	require.Equal(t, map[string]bool{"to": true, "draft.txt": false}, offered)

	// Copying it is refused as a failed precondition.
	stream, err := files.Copy(ctx, &entity.CopyFilesRequest{Sources: []*entity.FileOperationRef{fileRef(unsaved.ID)}, Destination: fileRef(destination.ID)})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	require.ErrorContains(t, err, "cannot be copied")

	// A folder copy streams its entries and reports what it left out.
	folder := &library.File{Name: "from", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, fixture.lib.SaveFile(ctx, folder))
	unsaved.ParentID = folder.ID
	require.NoError(t, fixture.lib.SaveFile(ctx, unsaved))
	stream, err = files.Copy(ctx, &entity.CopyFilesRequest{Sources: []*entity.FileOperationRef{fileRef(folder.ID)}, Destination: fileRef(destination.ID)})
	require.NoError(t, err)
	var summary *entity.FileOperationSummary
	var paths []string
	for {
		reply, err := stream.Recv()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		summary = reply.Result.Summary
		if entry := reply.Result.Entry; entry != nil {
			paths = append(paths, entry.TargetPath)
		}
	}
	require.Equal(t, []string{"to/from"}, paths)
	require.True(t, summary.Completed)
	require.EqualValues(t, 1, summary.SucceededCount)
	require.EqualValues(t, 1, summary.UnsavedCount)
}
