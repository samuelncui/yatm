package main

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestMediaListSearchRequest(t *testing.T) {
	// Capture the actual protobuf sent by the CLI transport.
	var filter *entity.MediaFilter
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaList: func(
			_ context.Context, request *entity.ListMediaRequest,
		) (*entity.ListMediaResponse, error) {
			filter = proto.Clone(request.GetList()).(*entity.MediaFilter)
			return &entity.ListMediaResponse{}, nil
		}})
	}, nil, nil)

	// A zero cursor explicitly chooses the ID-ascending first page; punctuation stays literal.
	exit, _, stderr := executeTestCLI(server.URL, "", "media", "list", "--query", "100%_ Travel",
		"--kind", "tape", "--limit", "20", "--after-id", "0")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, 1, recorder.count(entity.MediaService_List_FullMethodName))
	require.Equal(t, "100%_ Travel", filter.Query)
	require.Equal(t, []entity.MediaKind{entity.MediaKind_MEDIA_KIND_TAPE}, filter.Kinds)
	require.EqualValues(t, 20, filter.GetLimit())
	require.NotNil(t, filter.AfterId)
	require.Zero(t, filter.GetAfterId())
	require.Nil(t, filter.BeforeId)
}

func TestMediaListRejectsInvalidSearchCursors(t *testing.T) {
	// Invalid cursor choices are usage errors, without sending an RPC.
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{})
	}, nil, nil)
	for _, args := range [][]string{
		{"media", "list", "--after-id", "-1"},
		{"media", "list", "--after-id", "0", "--before-id", "5"},
		{"media", "list", "--before-id", "0"},
	} {
		exit, _, stderr := executeTestCLI(server.URL, "", args...)
		require.Equal(t, exitUsage, exit, stderr)
	}
	require.Zero(t, recorder.count(entity.MediaService_List_FullMethodName))
}

func TestMediaRenameSendsTheNameAndPrintsTheMedia(t *testing.T) {
	var renamed *entity.RenameMediaRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaRename: func(
			_ context.Context, request *entity.RenameMediaRequest,
		) (*entity.RenameMediaResponse, error) {
			renamed = proto.Clone(request).(*entity.RenameMediaRequest)
			return &entity.RenameMediaResponse{Media: &entity.Media{Id: request.Id, Name: "HSH721414ALN6M0 SN0A1B2C"}}, nil
		}})
	}, nil, nil)

	exit, stdout, stderr := executeTestCLI(server.URL, "", "media", "rename", "7", " HSH721414ALN6M0 SN0A1B2C ")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, 1, recorder.count(entity.MediaService_Rename_FullMethodName))
	require.EqualValues(t, 7, renamed.Id)
	require.Equal(t, "HSH721414ALN6M0 SN0A1B2C", renamed.Name)
	require.Contains(t, stdout, `"name":"HSH721414ALN6M0 SN0A1B2C"`)

	// An empty name or ID is a usage error that sends no RPC.
	for _, args := range [][]string{{"media", "rename", "7", "  "}, {"media", "rename", "0", "x"}} {
		exit, _, stderr := executeTestCLI(server.URL, "", args...)
		require.Equal(t, exitUsage, exit, stderr)
	}
	require.Equal(t, 1, recorder.count(entity.MediaService_Rename_FullMethodName))
}
