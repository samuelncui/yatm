package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestMutatingCommandsReachTransportWithoutLocalConfirmation(t *testing.T) {
	// A bare invocation writes; the request itself carries the dry-run decision.
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(output http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		output.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	// These mutating commands reach transport without a local confirmation gate.
	tests := []struct {
		name string
		args []string
	}{
		{name: "File remove", args: []string{"rm", "--library", "--source", "1"}},
		{name: "File move", args: []string{"mv", "--library", "--source", "1", "--destination", "0"}},
		{name: "Library trim", args: []string{"library", "trim", "--files"}},
		{name: "Media delete", args: []string{"media", "delete", "1"}},
		{name: "Job delete", args: []string{"job", "delete", "1"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := requests.Load()
			exit, _, _ := executeTestCLI(server.URL, "", test.args...)
			require.Equal(t, exitFailure, exit)
			require.Greater(t, requests.Load(), before, "the command must not stop at a local gate")
		})
	}
}

// TestTapeFormatStillRequiresBarcodeConfirmation retains explicit authorization for FORMAT.
func TestTapeFormatStillRequiresBarcodeConfirmation(t *testing.T) {
	var requests atomic.Int64
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaInspect: func(
			_ context.Context,
			_ *entity.InspectMediaRequest,
		) (*entity.InspectMediaResponse, error) {
			requests.Add(1)
			return &entity.InspectMediaResponse{Identity: "ABC123"}, nil
		}})
	}, nil, nil)

	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "format", "1",
		"--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tape A")
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "confirm-format")
}

func TestFileRemoveRetainsAllTargetsAndMutatesOnce(t *testing.T) {
	// Capture the operation submitted to the streamed executor.
	var operation *entity.FileOperationSpec
	var executions atomic.Int64
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterFilesServiceServer(server, &fileOperationStub{execute: func(request *entity.FileOperationSpec, stream operationTestStream) error {
			executions.Add(1)
			operation = proto.Clone(request).(*entity.FileOperationSpec)
			return stream.Send(&entity.FileOperationResult{Summary: &entity.FileOperationSummary{Completed: true, TotalItemCount: 2, SucceededCount: 2}})
		}})
	}, nil, nil)

	// The common server planner owns deduplication; CLI does not silently discard selections.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "rm", "--library", "--source", "7", "--source", "8", "--source", "7")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Contains(t, stdout, `"completed":true`)
	require.Zero(t, recorder.count(entity.FilesService_Get_FullMethodName))
	require.EqualValues(t, 1, executions.Load())
	require.Equal(t, entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, operation.Kind)
	require.Len(t, operation.Sources, 3)
	require.EqualValues(t, 7, operation.Sources[0].GetFileId())
	require.EqualValues(t, 8, operation.Sources[1].GetFileId())
}

func TestMediaAndJobDeleteValidateTargetsAndMutateOnce(t *testing.T) {
	// Return every requested target from each read-only preflight.
	var mediaDeleted *entity.DeleteMediaRequest
	var jobsDeleted *entity.DeleteJobsRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{
			mediaList: func(
				_ context.Context,
				request *entity.ListMediaRequest,
			) (*entity.ListMediaResponse, error) {
				media := make([]*entity.Media, 0, len(request.GetIds().Ids))
				for _, id := range request.GetIds().Ids {
					media = append(media, &entity.Media{Id: id})
				}
				return &entity.ListMediaResponse{Media: media}, nil
			},
			mediaDelete: func(
				_ context.Context,
				request *entity.DeleteMediaRequest,
			) (*entity.DeleteMediaResponse, error) {
				mediaDeleted = proto.Clone(request).(*entity.DeleteMediaRequest)
				return &entity.DeleteMediaResponse{}, nil
			},
		})
		entity.RegisterJobServiceServer(server, &stubJobService{
			get: func(
				_ context.Context,
				request *entity.GetJobRequest,
			) (*entity.GetJobResponse, error) {
				return &entity.GetJobResponse{Job: &entity.Job{Id: request.Id}}, nil
			},
			delete: func(
				_ context.Context,
				request *entity.DeleteJobsRequest,
			) (*entity.DeleteJobsResponse, error) {
				jobsDeleted = proto.Clone(request).(*entity.DeleteJobsRequest)
				return &entity.DeleteJobsResponse{}, nil
			},
		})
	}, nil, nil)

	// Delete the resolved Media set with one MGet and one mutation.
	exit, _, stderr := executeTestCLI(server.URL, "", "media", "delete", "3", "4")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, []int64{3, 4}, mediaDeleted.Ids)
	require.Equal(t, 1, recorder.count(entity.MediaService_List_FullMethodName))
	require.Equal(t, 1, recorder.count(entity.MediaService_Delete_FullMethodName))

	require.False(t, mediaDeleted.Dryrun)

	// Delete the resolved Job set after one lookup per retained Job.
	exit, _, stderr = executeTestCLI(server.URL, "", "job", "delete", "5", "6")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, []int64{5, 6}, jobsDeleted.Ids)
	require.False(t, jobsDeleted.Dryrun)
	require.Equal(t, 2, recorder.count(entity.JobService_Get_FullMethodName))
	require.Equal(t, 1, recorder.count(entity.JobService_Delete_FullMethodName))

	// A dry run carries the same resolved targets and marks the request instead of changing it.
	exit, _, stderr = executeTestCLI(server.URL, "", "media", "delete", "3", "--dryrun")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, []int64{3}, mediaDeleted.Ids)
	require.True(t, mediaDeleted.Dryrun)

	exit, _, stderr = executeTestCLI(server.URL, "", "job", "delete", "5", "--dryrun")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, []int64{5}, jobsDeleted.Ids)
	require.True(t, jobsDeleted.Dryrun)
}

func TestTapeWriteInspectsBarcodeBeforeMutation(t *testing.T) {
	// Return physical identities and one registered append-compatible Tape profile.
	var writes []*entity.WriteArchiveMediaRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{mediaList: func(_ context.Context, request *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
			return &entity.ListMediaResponse{Media: []*entity.Media{{Id: 8, Identity: "XYZ789", Kind: entity.MediaKind_MEDIA_KIND_TAPE, Profile: entity.NewTapeProfile(nil, "")}}}, nil
		}, mediaInspect: func(
			_ context.Context,
			request *entity.InspectMediaRequest,
		) (*entity.InspectMediaResponse, error) {
			switch request.GetIdentity() {
			case "ABC123":
				return &entity.InspectMediaResponse{Identity: "ABC123"}, nil
			case "XYZ789":
				return &entity.InspectMediaResponse{
					Identity: "XYZ789",
					Media: &entity.Media{
						Id:      8,
						Profile: entity.NewTapeProfile(nil, ""),
					},
				}, nil
			default:
				return &entity.InspectMediaResponse{Identity: "ABC123"}, nil
			}
		}})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
			_ context.Context,
			request *entity.WriteArchiveMediaRequest,
		) (*entity.WriteArchiveMediaResponse, error) {
			writes = append(writes, proto.Clone(request).(*entity.WriteArchiveMediaRequest))
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	// FORMAT binds the confirmation to the barcode returned by the physical inspection.
	exit, _, stderr := executeTestCLI(
		server.URL,
		"",
		"archive", "write", "tape", "format", "31", "--format", "ltfs_v1", "--series", "5",
		"--device", " /dev/nst0 ", "--barcode", "ABC123", "--name", "Tape A",
		"--confirm-format", "ABC123",
	)
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, writes, 1)
	formatTarget := writes[0].Target
	require.Equal(t, "/dev/nst0", formatTarget.Device)
	require.Equal(t, "ABC123", formatTarget.Identity)
	require.Equal(t, "Tape A", formatTarget.Name)
	require.EqualValues(t, 5, formatTarget.GetSeriesId())
	require.Equal(t, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, formatTarget.Mode)

	// Append uses the inspected, registered ltfs_v1 Media profile.
	exit, _, stderr = executeTestCLI(
		server.URL,
		"",
		"archive", "write", "tape", "append", "31",
		"--device", "/dev/nst0", "--barcode", "XYZ789",
	)
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, writes, 2)
	appendTarget := writes[1].Target
	require.Equal(t, "XYZ789", appendTarget.Identity)
	require.Equal(t, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, appendTarget.Mode)

	// The confirmation must match the identity returned by that inspection.
	exit, stdout, stderr := executeTestCLI(
		server.URL,
		"",
		"archive", "write", "tape", "format", "31", "--format", "ltfs_v1",
		"--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tape B",
		"--confirm-format", "WRONG1",
	)
	require.Equal(t, exitUsage, exit)
	require.Empty(t, stdout)
	require.Len(t, writes, 2)

	// A mismatched physical barcode stops before WriteMedia.
	exit, stdout, stderr = executeTestCLI(
		server.URL,
		"",
		"archive", "write", "tape", "format", "31", "--format", "ltfs_v1",
		"--device", "/dev/nst0", "--barcode", "MNO456", "--name", "Tape B",
		"--confirm-format", "MNO456",
	)
	require.Equal(t, exitUsage, exit)
	require.Empty(t, stdout)
	require.Len(t, writes, 2)
	require.Equal(t, 3, recorder.count(entity.MediaService_Inspect_FullMethodName))
	require.Equal(t, 2, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
}

func TestTapeFormatWithEmptyCartridgeMemoryBarcode(t *testing.T) {
	// FORMAT accepts a supplied identity only after a successful empty physical probe.
	tests := []struct {
		name         string
		barcode      string
		confirmation string
		inspected    *entity.InspectMediaResponse
		inspectError error
		exit         int
	}{
		{name: "supplied barcode", barcode: "ABC123", confirmation: "ABC123", inspected: &entity.InspectMediaResponse{}, exit: exitSuccess},
		{name: "normalized barcode", barcode: " abc123 ", confirmation: "ABC123", inspected: &entity.InspectMediaResponse{}, exit: exitSuccess},
		{name: "wrong confirmation", barcode: "ABC123", confirmation: "XYZ789", inspected: &entity.InspectMediaResponse{}, exit: exitUsage},
		{name: "invalid barcode", barcode: "ABC/23", confirmation: "ABC/23", inspected: &entity.InspectMediaResponse{}, exit: exitUsage},
		{name: "short barcode", barcode: "ABC12", confirmation: "ABC12", inspected: &entity.InspectMediaResponse{}, exit: exitUsage},
		{name: "mismatched cartridge memory barcode", barcode: "ABC123", confirmation: "ABC123", inspected: &entity.InspectMediaResponse{Identity: "XYZ789"}, exit: exitUsage},
		{name: "probe error", barcode: "ABC123", confirmation: "ABC123", inspectError: errors.New("Tape probe failed"), exit: exitFailure},
		{name: "registered Media", barcode: "ABC123", confirmation: "ABC123", inspected: &entity.InspectMediaResponse{Media: &entity.Media{Id: 7}}, exit: exitUsage},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Inspect through the real CLI transport and capture any attempted mutation.
			var written *entity.ArchiveMediaTarget
			var inspectedIdentity string
			server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
				entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
				registerTestServices(server, &stubService{mediaInspect: func(
					_ context.Context, request *entity.InspectMediaRequest,
				) (*entity.InspectMediaResponse, error) {
					inspectedIdentity = request.GetIdentity()
					return test.inspected, test.inspectError
				}})
				entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
					_ context.Context, request *entity.WriteArchiveMediaRequest,
				) (*entity.WriteArchiveMediaResponse, error) {
					written = proto.Clone(request.Target).(*entity.ArchiveMediaTarget)
					return &entity.WriteArchiveMediaResponse{}, nil
				}})
			}, nil, nil)

			// Confirmation authorizes one explicit FORMAT; every refusal stops before WriteMedia.
			exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "format", "31", "--format", "ltfs_v1",
				"--device", "/dev/nst0", "--barcode", test.barcode, "--name", "New Tape", "--confirm-format", test.confirmation)
			require.Equal(t, test.exit, exit, stderr)
			if recorder.count(entity.MediaService_Inspect_FullMethodName) > 0 {
				require.Equal(t, "ABC123", inspectedIdentity)
			}
			if test.exit != exitSuccess {
				require.Nil(t, written)
				require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
				return
			}
			require.True(t, proto.Equal(&entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: "ABC123", Name: "New Tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: testBuiltinCompression(), Profile: entity.NewTapeProfile(nil, "")}, written))
			require.Equal(t, 1, recorder.count(entity.MediaService_Inspect_FullMethodName))
			require.Equal(t, 1, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
		})
	}
}

func TestTapeAppendRejectsEmptyCartridgeMemoryBarcode(t *testing.T) {
	// Registered metadata cannot substitute for the physical identity when appending.
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{mediaList: func(_ context.Context, _ *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
			return &entity.ListMediaResponse{Media: []*entity.Media{{Id: 7, Identity: "ABC123", Kind: entity.MediaKind_MEDIA_KIND_TAPE, Profile: entity.NewTapeProfile(nil, "")}}}, nil
		}, mediaInspect: func(
			_ context.Context, _ *entity.InspectMediaRequest,
		) (*entity.InspectMediaResponse, error) {
			return &entity.InspectMediaResponse{Media: &entity.Media{Id: 7,
				Profile: entity.NewTapeProfile(nil, "")}}, nil
		}})
	}, nil, nil)

	// The existing APPEND command retains its strict inspection gate.
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "append", "31",
		"--device", "/dev/nst0", "--barcode", "ABC123")
	require.Equal(t, exitUsage, exit, stderr)
	require.Equal(t, 1, recorder.count(entity.MediaService_Inspect_FullMethodName))
	require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
}

func TestDiscWriteSendsTheConcreteReadBackChoice(t *testing.T) {
	saved := &stubDeviceSettingsService{value: &entity.DeviceSettings{Devices: []*entity.DeviceConfig{
		{Device: "/dev/sr0", Options: &entity.DeviceConfig_Disc{Disc: &entity.DiscDeviceSettings{ReadBack: proto.Bool(false)}}},
	}}}
	var writes []*entity.WriteArchiveMediaRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, saved)
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
			_ context.Context,
			request *entity.WriteArchiveMediaRequest,
		) (*entity.WriteArchiveMediaResponse, error) {
			writes = append(writes, proto.Clone(request).(*entity.WriteArchiveMediaRequest))
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	// Omitting both flags copies the device's saved setting; each flag sends its choice without reading
	// it. Complete compression flags need no settings either.
	for _, flag := range []string{"", "--read-back", "--no-read-back"} {
		args := []string{"archive", "write", "disc", "7", "--device", " /dev/sr0 ", "--name", "D000001",
			"--compression", "on", "--compression-algorithm", "lz4", "--compression-level", "best", "--compression-workers", "3", "--compression-frame-size", "16"}
		if flag != "" {
			args = append(args, flag)
		}
		exit, _, stderr := executeTestCLI(server.URL, "", args...)
		require.Equal(t, exitSuccess, exit, stderr)
	}
	require.Len(t, writes, 3)
	require.Equal(t, "/dev/sr0", writes[0].Target.Device)
	require.NotNil(t, writes[0].Target.ReadBack)
	require.False(t, writes[0].Target.GetReadBack())
	require.True(t, writes[1].Target.GetReadBack())
	require.NotNil(t, writes[2].Target.ReadBack)
	require.False(t, writes[2].Target.GetReadBack())
	require.Equal(t, 1, recorder.count(entity.SettingsService_Get_FullMethodName))
	require.Equal(t, "lz4", writes[1].Target.GetCompression().GetAlgorithm())
	require.True(t, writes[1].Target.GetCompression().GetEnabled())

	// A device without saved settings burns with read-back on.
	saved.value = &entity.DeviceSettings{}
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "disc", "7", "--device", "/dev/sr0")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, writes, 4)
	require.NotNil(t, writes[3].Target.ReadBack)
	require.True(t, writes[3].Target.GetReadBack())

	exit, _, _ = executeTestCLI(server.URL, "", "archive", "write", "disc", "7", "--device", "/dev/sr0", "--name", "D", "--read-back", "--no-read-back")
	require.Equal(t, exitUsage, exit)
	require.Len(t, writes, 4)
}

func TestVolumeWriteNamesTheHardDisk(t *testing.T) {
	var writes []*entity.WriteArchiveMediaRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
			_ context.Context,
			request *entity.WriteArchiveMediaRequest,
		) (*entity.WriteArchiveMediaResponse, error) {
			writes = append(writes, proto.Clone(request).(*entity.WriteArchiveMediaRequest))
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	// The disk, its Script group, the record's name and the expected filesystem UUID reach the server as one flat target.
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7", "--device", " /dev/disk/by-id/ata-A ")
	require.Equal(t, exitSuccess, exit, stderr)
	exit, _, stderr = executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7", "--device", "/dev/disk/by-id/ata-B",
		"--script-group", "btrfs-zoned", "--name", "Disk B", "--expect-identity", "0f8fad5b-d9cb-469f-a165-70867728950e")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, writes, 2)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, writes[0].Target.Kind)
	require.Equal(t, "/dev/disk/by-id/ata-A", writes[0].Target.Device)
	require.Equal(t, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, writes[0].Target.Mode)
	require.Empty(t, writes[0].Target.ScriptGroup)
	require.Empty(t, writes[0].Target.Identity)
	require.Equal(t, "btrfs-zoned", writes[1].Target.ScriptGroup)
	require.Equal(t, "Disk B", writes[1].Target.Name)
	require.Equal(t, "0f8fad5b-d9cb-469f-a165-70867728950e", writes[1].Target.Identity)

	// The device is mandatory.
	exit, _, _ = executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7")
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7", "--device", " ")
	require.Equal(t, exitUsage, exit)
	require.Len(t, writes, 2)
}

// TestVolumeFormatRequiresTheDeviceNameConfirmation keeps FORMAT's explicit authorization: the disk is erased
// only after its device name is repeated, and a mismatch stops before any request.
func TestVolumeFormatRequiresTheDeviceNameConfirmation(t *testing.T) {
	var writes []*entity.WriteArchiveMediaRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(
			_ context.Context,
			request *entity.WriteArchiveMediaRequest,
		) (*entity.WriteArchiveMediaResponse, error) {
			writes = append(writes, proto.Clone(request).(*entity.WriteArchiveMediaRequest))
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)
	const device = "/dev/disk/by-id/ata-A"

	// Without the confirmation, or with another device name, nothing is sent.
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "volume", "format", "7", "--device", device)
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "confirm-format")
	exit, _, stderr = executeTestCLI(server.URL, "", "archive", "write", "volume", "format", "7", "--device", device, "--confirm-format", "/dev/disk/by-id/ata-B")
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "confirm-format")
	require.Empty(t, writes)
	require.Zero(t, recorder.count(entity.SettingsService_Get_FullMethodName), "a mismatch stops before any request")

	// The exact device name starts the FORMAT of the unnamed disk, with no expected identity.
	exit, _, stderr = executeTestCLI(server.URL, "", "archive", "write", "volume", "format", "7", "--device", " "+device+" ",
		"--confirm-format", device, "--script-group", "ext4", "--name", "Photos")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Len(t, writes, 1)
	target := writes[0].Target
	require.Equal(t, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, target.Mode)
	require.Equal(t, device, target.Device)
	require.Equal(t, "ext4", target.ScriptGroup)
	require.Equal(t, "Photos", target.Name)
	require.Empty(t, target.Identity)

	// APPEND has no confirmation flag, and FORMAT takes no expected identity.
	exit, _, _ = executeTestCLI(server.URL, "", "archive", "write", "volume", "append", "7", "--device", device, "--confirm-format", device)
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "archive", "write", "volume", "format", "7", "--device", device, "--confirm-format", device, "--expect-identity", "x")
	require.Equal(t, exitUsage, exit)
	require.Len(t, writes, 1)
}
