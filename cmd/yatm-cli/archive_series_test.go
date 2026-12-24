package main

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestArchiveCreateClosesAMediaSeries(t *testing.T) {
	var created []*entity.CreateArchiveJobRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{create: func(
			_ context.Context, request *entity.CreateArchiveJobRequest,
		) (*entity.CreateArchiveJobResponse, error) {
			created = append(created, proto.Clone(request).(*entity.CreateArchiveJobRequest))
			return &entity.CreateArchiveJobResponse{Job: &entity.Job{Id: 9}}, nil
		}})
	}, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "create", "--close-series", "5", "--priority", "3")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, created, 1)
	require.True(t, proto.Equal(&entity.CreateArchiveJobRequest{Priority: 3, PreviewPolicy: entity.PreviewPolicy_PREVIEW_POLICY_NONE,
		Spec: &entity.ArchiveJobSpec{CloseSeriesId: proto.Int64(5)}}, created[0]), "%v", created[0])

	// Closing takes no files, so nothing that chooses or treats files goes with it.
	for _, extra := range [][]string{{"--file-id", "0"}, {"--location", "1:docs"}, {"--target-media", "2"}, {"--no-signature-cache"},
		{"--preview-policy", "missing-only"}, {"--close-series", "0"}} {
		exit, _, _ = executeTestCLI(server.URL, "", append([]string{"archive", "create", "--close-series", "5"}, extra...)...)
		require.Equal(t, exitUsage, exit, extra)
	}
	require.Len(t, created, 1)
}

func TestArchiveWritesNameTheSeriesOfANewMedia(t *testing.T) {
	var writes []*entity.WriteArchiveMediaRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
			_ context.Context, request *entity.WriteArchiveMediaRequest,
		) (*entity.WriteArchiveMediaResponse, error) {
			writes = append(writes, proto.Clone(request).(*entity.WriteArchiveMediaRequest))
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)
	const disk = "/dev/disk/by-id/ata-A"
	format := []string{"archive", "write", "volume", "format", "7", "--device", disk, "--confirm-format", disk}
	burn := []string{"archive", "write", "disc", "7", "--device", "/dev/sr0", "--read-back"}
	for _, command := range [][]string{format, burn} {
		// Without the option the new Media stays outside a series.
		writes = nil
		exit, _, stderr := executeTestCLI(server.URL, "", command...)
		require.Equal(t, exitSuccess, exit, stderr)
		exit, _, stderr = executeTestCLI(server.URL, "", append(command, "--series", "5")...)
		require.Equal(t, exitSuccess, exit, stderr)
		require.Len(t, writes, 2)
		require.Nil(t, writes[0].Target.SeriesId)
		require.EqualValues(t, 5, writes[1].Target.GetSeriesId())
		exit, _, _ = executeTestCLI(server.URL, "", append(command, "--series", "0")...)
		require.Equal(t, exitUsage, exit)
		require.Len(t, writes, 2)
	}

	// An APPEND continues the series of its Media and takes no choice.
	exit, _, _ := executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7", "--device", disk, "--series", "5")
	require.Equal(t, exitUsage, exit)
	require.Len(t, writes, 2)
}
