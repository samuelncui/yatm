package apis_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type requestKey struct{}

func TestWritesOutliveTheirCaller(t *testing.T) {
	// A write keeps the request's values but not its cancellation; a read stops with its caller.
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), requestKey{}, "value"))
	cancel()
	for method, survives := range map[string]bool{
		entity.FilesService_MergeIdentical_FullMethodName: true,
		entity.FilesService_Get_FullMethodName:            false,
	} {
		_, err := apis.UnaryServerInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method},
			func(handled context.Context, _ any) (any, error) {
				require.Equal(t, "value", handled.Value(requestKey{}))
				require.Equal(t, survives, handled.Err() == nil, method)
				return nil, nil
			})
		require.NoError(t, err)
	}
}

type goneStream struct {
	grpc.ServerStream
	ctx   context.Context
	err   error
	sends int
}

func (s *goneStream) Context() context.Context { return s.ctx }
func (s *goneStream) SendMsg(any) error {
	s.sends++
	return s.err
}

func TestStreamingWriteGoesOnAfterItsCallerLeaves(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	stream := &goneStream{ctx: gone, err: errors.New("stream closed")}
	err := apis.StreamServerInterceptor(nil, stream, &grpc.StreamServerInfo{FullMethod: entity.FilesService_Move_FullMethodName},
		func(_ any, handled grpc.ServerStream) error {
			require.NoError(t, handled.Context().Err())
			for range 3 {
				require.NoError(t, handled.SendMsg(&entity.MoveFilesResponse{}))
			}
			return nil
		})
	require.NoError(t, err)
	require.Equal(t, 1, stream.sends, "nothing is sent once a send has failed")
}

func TestMoveFinishesAfterItsCallerLeaves(t *testing.T) {
	// The caller leaves after the first result; every selected File still reaches the destination.
	ctx := context.Background()
	fixture := newContentFixture(t)
	files := entity.NewFilesServiceClient(domainConnection(t, fixture.api))
	destination := &library.File{Name: "to", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	require.NoError(t, fixture.lib.SaveFile(ctx, destination))
	var sources []*entity.FileOperationRef
	var ids []int64
	for index := range 300 {
		file := &library.File{Name: fmt.Sprintf("file-%03d.txt", index), Mode: 0o644}
		require.NoError(t, fixture.lib.SaveFile(ctx, file))
		sources = append(sources, fileRef(file.ID))
		ids = append(ids, file.ID)
	}
	callCtx, leave := context.WithCancel(ctx)
	stream, err := files.Move(callCtx, &entity.MoveFilesRequest{Sources: sources, Destination: fileRef(destination.ID)})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)
	leave()
	require.Eventually(t, func() bool {
		for _, id := range ids {
			file, err := fixture.lib.GetFile(ctx, id)
			if err != nil || file.ParentID != destination.ID {
				return false
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond)
}
