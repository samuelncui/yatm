package main

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestHelpUsesExecutableName(t *testing.T) {
	// Render root help through the production parser.
	var stdout bytes.Buffer
	exit := run([]string{"--help"}, nil, &stdout, new(bytes.Buffer))

	// Keep the installed executable name visible in the public interface.
	require.Equal(t, exitSuccess, exit)
	require.Contains(t, stdout.String(), "Usage:\n  yatm-cli [OPTIONS] <command>")
}

type stubService struct {
	entity.UnimplementedMediaServiceServer
	entity.UnimplementedLibraryServiceServer
	mediaList     func(context.Context, *entity.ListMediaRequest) (*entity.ListMediaResponse, error)
	mediaInspect  func(context.Context, *entity.InspectMediaRequest) (*entity.InspectMediaResponse, error)
	mediaRename   func(context.Context, *entity.RenameMediaRequest) (*entity.RenameMediaResponse, error)
	mediaDelete   func(context.Context, *entity.DeleteMediaRequest) (*entity.DeleteMediaResponse, error)
	tapeWrites    func(context.Context, *entity.ListTapeWritesRequest) (*entity.ListTapeWritesResponse, error)
	deviceList    func(context.Context, *entity.ListDevicesRequest) (*entity.ListDevicesResponse, error)
	deviceInspect func(context.Context, *entity.InspectDeviceRequest) (*entity.InspectDeviceResponse, error)
	libraryTrim   func(context.Context, *entity.TrimLibraryRequest) (*entity.TrimLibraryResponse, error)
}

func (s *stubService) List(
	ctx context.Context,
	request *entity.ListMediaRequest,
) (*entity.ListMediaResponse, error) {
	if s.mediaList != nil {
		return s.mediaList(ctx, request)
	}
	return &entity.ListMediaResponse{}, nil
}

func (s *stubService) Inspect(
	ctx context.Context,
	request *entity.InspectMediaRequest,
) (*entity.InspectMediaResponse, error) {
	if s.mediaInspect != nil {
		return s.mediaInspect(ctx, request)
	}
	return &entity.InspectMediaResponse{}, nil
}

func (s *stubService) ListTapeWrites(ctx context.Context, request *entity.ListTapeWritesRequest) (*entity.ListTapeWritesResponse, error) {
	if s.tapeWrites != nil {
		return s.tapeWrites(ctx, request)
	}
	return &entity.ListTapeWritesResponse{}, nil
}

func (s *stubService) Rename(
	ctx context.Context,
	request *entity.RenameMediaRequest,
) (*entity.RenameMediaResponse, error) {
	if s.mediaRename != nil {
		return s.mediaRename(ctx, request)
	}
	return &entity.RenameMediaResponse{}, nil
}

func (s *stubService) Delete(
	ctx context.Context,
	request *entity.DeleteMediaRequest,
) (*entity.DeleteMediaResponse, error) {
	if s.mediaDelete != nil {
		return s.mediaDelete(ctx, request)
	}
	return &entity.DeleteMediaResponse{}, nil
}

func (s *stubService) ListDevices(
	ctx context.Context,
	request *entity.ListDevicesRequest,
) (*entity.ListDevicesResponse, error) {
	if s.deviceList != nil {
		return s.deviceList(ctx, request)
	}
	return &entity.ListDevicesResponse{}, nil
}

func (s *stubService) InspectDevice(
	ctx context.Context,
	request *entity.InspectDeviceRequest,
) (*entity.InspectDeviceResponse, error) {
	if s.deviceInspect != nil {
		return s.deviceInspect(ctx, request)
	}
	return &entity.InspectDeviceResponse{Writable: request.WriteTarget != nil}, nil
}

func (s *stubService) Trim(
	ctx context.Context,
	request *entity.TrimLibraryRequest,
) (*entity.TrimLibraryResponse, error) {
	if s.libraryTrim != nil {
		return s.libraryTrim(ctx, request)
	}
	return &entity.TrimLibraryResponse{}, nil
}

func TestArchiveCreatePreservesSelectionsAndUsesProtoJSON(t *testing.T) {
	// Capture logical and physical selections without resolving raw filesystem paths.
	var created *entity.CreateArchiveJobRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{create: func(
			_ context.Context,
			request *entity.CreateArchiveJobRequest,
		) (*entity.CreateArchiveJobResponse, error) {
			created = proto.Clone(request).(*entity.CreateArchiveJobRequest)
			return &entity.CreateArchiveJobResponse{
				Job: &entity.Job{Id: 9_007_199_254_740_993},
			}, nil
		}})
	}, nil, nil)

	// Create the Job through the real parser and gRPC-Web transport.
	exit, stdout, stderr := executeTestCLI(
		server.URL,
		"",
		"archive", "create", "--file-id", "12", "--location", "4:clip.mov", "--scope", "saved",
		"--priority", "7", "--preview-policy", "missing-only", "--force-rehash", "--no-signature-cache",
	)

	// Verify source scope, flags, and string-encoded 64-bit JSON fields.
	require.Equal(t, exitSuccess, exit, stderr)
	require.JSONEq(t, `{"job":{"id":"9007199254740993"}}`, stdout)
	require.Empty(t, stderr)
	require.Equal(t, 1, recorder.count(entity.ArchiveJobService_Create_FullMethodName))
	require.Equal(t, int64(7), created.Priority)
	require.Equal(t, entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY, created.PreviewPolicy)
	require.True(t, created.ForceRehash)
	require.NotNil(t, created.Spec.WriteSignatureCache)
	require.False(t, *created.Spec.WriteSignatureCache)
	require.Len(t, created.Spec.Selections, 2)
	require.EqualValues(t, 12, created.Spec.Selections[0].GetLibrary().FileId)
	require.Equal(t, entity.FileScope_FILE_SCOPE_SAVED, created.Spec.Selections[0].Scope)
	require.EqualValues(t, 4, created.Spec.Selections[1].GetLocation().LocationId)
	require.Equal(t, "clip.mov", created.Spec.Selections[1].GetLocation().Path)
}

func TestArchiveTargetMediaFlag(t *testing.T) {
	// Capture the frozen target on create and review, and print both skip counts with progress.
	var created *entity.CreateArchiveJobRequest
	var estimated *entity.EstimateArchiveJobRequest
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{
			create: func(_ context.Context, request *entity.CreateArchiveJobRequest) (*entity.CreateArchiveJobResponse, error) {
				created = proto.Clone(request).(*entity.CreateArchiveJobRequest)
				return &entity.CreateArchiveJobResponse{Job: &entity.Job{Id: 9}}, nil
			},
			estimate: func(_ context.Context, request *entity.EstimateArchiveJobRequest) (*entity.EstimateArchiveJobResponse, error) {
				estimated = proto.Clone(request).(*entity.EstimateArchiveJobRequest)
				return &entity.EstimateArchiveJobResponse{Result: &entity.SelectionInspectionResult{FileCount: 3, SkippedTargetReachedCount: proto.Int64(0)}}, nil
			},
			getProgress: func(context.Context, *entity.GetArchiveJobProgressRequest) (*entity.GetArchiveJobProgressResponse, error) {
				return &entity.GetArchiveJobProgressResponse{SkippedTargetReachedCount: proto.Int64(2), SkippedAlreadyOnMediaCount: proto.Int64(0)}, nil
			},
		})
		entity.RegisterJobServiceServer(server, &stubJobService{get: func(_ context.Context, request *entity.GetJobRequest) (*entity.GetJobResponse, error) {
			return &entity.GetJobResponse{Job: &entity.Job{Id: request.Id, Kind: entity.JobKind_JOB_KIND_ARCHIVE}}, nil
		}})
	}, nil, nil)

	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "create", "--file-id", "12", "--target-media", "2")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, proto.Uint32(2), created.Spec.TargetMediaCount)
	exit, _, stderr = executeTestCLI(server.URL, "", "archive", "create", "--file-id", "12")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Nil(t, created.Spec.TargetMediaCount)
	exit, stdout, stderr := executeTestCLI(server.URL, "", "archive", "estimate", "--file-id", "12", "--target-media", "1")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, proto.Uint32(1), estimated.TargetMediaCount)
	require.JSONEq(t, `{"file_count":"3","skipped_target_reached_count":"0"}`, stdout)
	exit, stdout, stderr = executeTestCLI(server.URL, "", "job", "progress", "9")
	require.Equal(t, exitSuccess, exit, stderr)
	require.JSONEq(t, `{"skipped_target_reached_count":"2","skipped_already_on_media_count":"0"}`, stdout)

	// Zero and Restore use are rejected before any request.
	before := recorder.count(entity.ArchiveJobService_Create_FullMethodName)
	exit, _, _ = executeTestCLI(server.URL, "", "archive", "create", "--file-id", "12", "--target-media", "0")
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "restore", "estimate", "--file-id", "12", "--target-media", "1")
	require.Equal(t, exitUsage, exit)
	require.Equal(t, before, recorder.count(entity.ArchiveJobService_Create_FullMethodName))
}

func TestListPaginationRequests(t *testing.T) {
	// Capture page controls across the three public pagination shapes.
	var mediaRequest *entity.ListMediaRequest
	var jobRequests []*entity.ListJobsRequest
	var scanRequest *entity.ListScanJobEntriesRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaList: func(
			_ context.Context,
			request *entity.ListMediaRequest,
		) (*entity.ListMediaResponse, error) {
			mediaRequest = proto.Clone(request).(*entity.ListMediaRequest)
			return &entity.ListMediaResponse{HasMore: true}, nil
		}})
		entity.RegisterJobServiceServer(server, &stubJobService{get: func(_ context.Context, request *entity.GetJobRequest) (*entity.GetJobResponse, error) {
			return &entity.GetJobResponse{Job: &entity.Job{Id: request.Id, Kind: entity.JobKind_JOB_KIND_SCAN}}, nil
		}, list: func(
			_ context.Context,
			request *entity.ListJobsRequest,
		) (*entity.ListJobsResponse, error) {
			jobRequests = append(jobRequests, proto.Clone(request).(*entity.ListJobsRequest))
			return &entity.ListJobsResponse{}, nil
		}})
		entity.RegisterScanJobServiceServer(server, &stubScanJobService{listEntries: func(
			_ context.Context,
			request *entity.ListScanJobEntriesRequest,
		) (*entity.ListScanJobEntriesResponse, error) {
			scanRequest = proto.Clone(request).(*entity.ListScanJobEntriesRequest)
			return &entity.ListScanJobEntriesResponse{}, nil
		}})
	}, nil, nil)

	// Execute one bounded page request for each shape.
	commands := [][]string{
		{"media", "list", "--kind", "volume", "--limit", "5", "--before-id", "2"},
		{"job", "list", "--limit", "4", "--before-id", "99", "--snapshot-revision", "12"},
		{"job", "changes", "--after-revision", "10", "--limit", "3"},
		{"scan", "results", "8", "--limit", "6", "--cursor", "9", "--order", "desc", "--include-total"},
	}
	for _, args := range commands {
		exit, _, stderr := executeTestCLI(server.URL, "", args...)
		require.Equal(t, exitSuccess, exit, stderr)
	}

	// Preserve every caller-provided cursor and bound in the corresponding protobuf request.
	require.Equal(t, []entity.MediaKind{entity.MediaKind_MEDIA_KIND_VOLUME}, mediaRequest.GetList().Kinds)
	require.Equal(t, int64(5), *mediaRequest.GetList().Limit)
	require.Equal(t, int64(2), *mediaRequest.GetList().BeforeId)
	require.Len(t, jobRequests, 2)
	require.Equal(t, int64(4), *jobRequests[0].Filter.Limit)
	require.Equal(t, int64(99), *jobRequests[0].Filter.BeforeId)
	require.Equal(t, int64(12), *jobRequests[0].Filter.SnapshotRevision)
	require.Equal(t, int64(10), *jobRequests[1].Filter.ChangedAfterRevision)
	require.Equal(t, int64(3), *jobRequests[1].Filter.Limit)
	require.Equal(t, int64(8), scanRequest.Id)
	require.Equal(t, int32(6), scanRequest.Limit)
	require.EqualValues(t, "9", scanRequest.GetCursor())
	require.Equal(t, entity.JobResultOrder_JOB_RESULT_ORDER_DESCENDING, scanRequest.GetOrder())
	require.True(t, scanRequest.GetIncludeTotal())
}

func TestTapeDeviceCommands(t *testing.T) {
	// Retain configured Tape and Disc devices regardless of availability.
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{
			deviceList: func(
				context.Context,
				*entity.ListDevicesRequest,
			) (*entity.ListDevicesResponse, error) {
				return &entity.ListDevicesResponse{Devices: []*entity.DeviceSummary{
					{Device: "/dev/nst0", Kind: entity.DeviceKind_DEVICE_KIND_TAPE},
					{Device: "/dev/nst1", Kind: entity.DeviceKind_DEVICE_KIND_TAPE, Busy: true, Detail: "Archive owns the device"},
					{Device: "/dev/sr0", Kind: entity.DeviceKind_DEVICE_KIND_DISC},
					{Device: "/dev/disk/by-id/ata-A", Kind: entity.DeviceKind_DEVICE_KIND_VOLUME, State: entity.DeviceState_DEVICE_STATE_MOUNTED_ELSEWHERE,
						CapacityBytes: 8 << 40, Detail: "mounted at /mnt/a"},
				}, ScriptGroups: []*entity.ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, CanFormat: true}}}, nil
			},
		})
	}, nil, nil)

	// Return configured Tape devices and their independent availability as ProtoJSON.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "device", "list")
	require.Equal(t, exitSuccess, exit, stderr)
	require.JSONEq(t, `{"devices":[
		{"device":"/dev/nst0","kind":"DEVICE_KIND_TAPE"},
		{"device":"/dev/nst1","kind":"DEVICE_KIND_TAPE","busy":true,"detail":"Archive owns the device"},
		{"device":"/dev/sr0","kind":"DEVICE_KIND_DISC"},
		{"device":"/dev/disk/by-id/ata-A","kind":"DEVICE_KIND_VOLUME","state":"DEVICE_STATE_MOUNTED_ELSEWHERE","capacity_bytes":"8796093022208","detail":"mounted at /mnt/a"}
	],"script_groups":[{"name":"ext4","types":["HDD"],"can_format":true}]}`, stdout)
}

func TestMediaWritesListsTheWritesToATape(t *testing.T) {
	var request *entity.ListTapeWritesRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{tapeWrites: func(_ context.Context, received *entity.ListTapeWritesRequest) (*entity.ListTapeWritesResponse, error) {
			request = received
			return &entity.ListTapeWritesResponse{HasMore: true, Reports: []*entity.TapeWriteReport{{
				Write:   &entity.TapeWrite{WrittenAtNs: 5, JobId: 9, DriveSerial: "DRV1", DataBytes: proto.Uint64(7)},
				Quality: entity.TapeWriteQuality_TAPE_WRITE_QUALITY_UNKNOWN}}}, nil
		}})
	}, nil, nil)

	for _, test := range []struct {
		args []string
		want *entity.ListTapeWritesRequest
	}{
		{[]string{"3"}, &entity.ListTapeWritesRequest{Id: 3}},
		{[]string{"3", "--limit", "2", "--offset", "4"}, &entity.ListTapeWritesRequest{Id: 3, Limit: proto.Int64(2), Offset: proto.Int64(4)}},
	} {
		exit, stdout, stderr := executeTestCLI(server.URL, "", append([]string{"media", "writes"}, test.args...)...)
		require.Equal(t, exitSuccess, exit, stderr)
		require.True(t, proto.Equal(test.want, request), "%v", request)
		require.JSONEq(t, `{"reports":[{"write":{"written_at_ns":"5","job_id":"9","drive_serial":"DRV1","data_bytes":"7"},"quality":"TAPE_WRITE_QUALITY_UNKNOWN"}],"has_more":true}`, stdout)
	}

	// A missing or invalid Media ID and invalid bounds are usage errors before any request.
	request = nil
	for _, args := range [][]string{{}, {"0"}, {"3", "--limit", "0"}, {"3", "--offset=-1"}} {
		exit, _, _ := executeTestCLI(server.URL, "", append([]string{"media", "writes"}, args...)...)
		require.Equal(t, exitUsage, exit, "%v", args)
	}
	require.Nil(t, request)
}

func TestMediaInspectDiscSendsTheDeviceTarget(t *testing.T) {
	var target *entity.InspectMediaRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaInspect: func(
			_ context.Context, request *entity.InspectMediaRequest,
		) (*entity.InspectMediaResponse, error) {
			target = request
			return &entity.InspectMediaResponse{Identity: "4f1c0a2b3c4d5e6f", Profile: entity.NewDiscProfile("PHOTOS")}, nil
		}})
	}, nil, nil)

	// The device name is trimmed and the facts print as ProtoJSON.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "media", "inspect", "disc", "--device", " /dev/sr0 ")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "/dev/sr0", target.Device)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, target.Kind)
	require.JSONEq(t, `{"identity":"4f1c0a2b3c4d5e6f","profile":{"label":"PHOTOS","disc":{}}}`, stdout)

	// A missing or blank device is a usage error before any request.
	target = nil
	exit, _, _ = executeTestCLI(server.URL, "", "media", "inspect", "disc")
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "media", "inspect", "disc", "--device", "  ")
	require.Equal(t, exitUsage, exit)
	require.Nil(t, target)
}

func TestMediaInspectVolumeSendsTheHardDisk(t *testing.T) {
	var target *entity.InspectMediaRequest
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{mediaInspect: func(
			_ context.Context, request *entity.InspectMediaRequest,
		) (*entity.InspectMediaResponse, error) {
			target = request
			return &entity.InspectMediaResponse{
				Identity: "8d1f", Profile: &entity.MediaProfile{Type: "HDD", SerialNumber: "S1", Label: "archive"},
				RecommendedScriptGroup: "ext4",
				Signatures:             []*entity.DiskSignature{{Type: "ext4", Uuid: "1111-2222", Label: "OLD", Offset: "0x438"}},
			}, nil
		}})
	}, nil, nil)

	// The device is trimmed; the identified profile and the recommended Script group print as ProtoJSON.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "media", "inspect", "volume", "--device", " /dev/disk/by-id/ata-A ")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "/dev/disk/by-id/ata-A", target.Device)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, target.Kind)
	require.JSONEq(t, `{"identity":"8d1f","profile":{"type":"HDD","serial_number":"S1","label":"archive"},"recommended_script_group":"ext4","signatures":[{"type":"ext4","uuid":"1111-2222","label":"OLD","offset":"0x438"}]}`, stdout)

	// The removed --uuid selector, a missing device and a blank device send nothing.
	target = nil
	exit, _, _ = executeTestCLI(server.URL, "", "media", "inspect", "volume", "--uuid", "x")
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "media", "inspect", "volume")
	require.Equal(t, exitUsage, exit)
	exit, _, _ = executeTestCLI(server.URL, "", "media", "inspect", "volume", "--device", "  ")
	require.Equal(t, exitUsage, exit)
	require.Nil(t, target)
}

func TestRPCErrorUsesConnectCode(t *testing.T) {
	// Return one typed gRPC NotFound error through the gRPC-Web wrapper.
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterJobServiceServer(server, &stubJobService{get: func(
			context.Context,
			*entity.GetJobRequest,
		) (*entity.GetJobResponse, error) {
			return nil, status.Error(codes.NotFound, "missing Job")
		}})
	}, nil, nil)

	// Preserve the Connect code in the CLI error envelope.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "job", "get", "41")
	require.Equal(t, exitFailure, exit)
	require.Empty(t, stdout)
	var output errorOutput
	require.NoError(t, json.Unmarshal([]byte(stderr), &output))
	require.Equal(t, "not_found", output.Code)
}

func TestInvalidArgumentsReturnUsageExit(t *testing.T) {
	// Cover validation decisions that must finish before any transport call.
	tests := []struct {
		name string
		args []string
	}{
		{name: "negative timeout", args: []string{"--timeout", "-1s", "status"}},
		{name: "invalid File ID", args: []string{"files", "get", "--file-id=-2"}},
		{name: "zero limit", args: []string{"media", "list", "--limit", "0"}},
		{name: "metadata root", args: []string{"files", "metadata", "--file-id", "0", "--note", "x"}},
		{name: "Preview option dependency", args: []string{"archive", "create", "a", "--force-rehash"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exit, stdout, stderr := executeTestCLI("http://127.0.0.1:1", "", test.args...)
			require.Equal(t, exitUsage, exit)
			require.Empty(t, stdout)
			var output errorOutput
			require.NoError(t, json.Unmarshal([]byte(stderr), &output))
			require.Equal(t, "usage", output.Code)
		})
	}
}

func registerTestServices(server *grpc.Server, service *stubService) {
	entity.RegisterMediaServiceServer(server, service)
	entity.RegisterLibraryServiceServer(server, service)
}

func TestMediaKindsMapsEveryChoice(t *testing.T) {
	require.Equal(t, []entity.MediaKind{
		entity.MediaKind_MEDIA_KIND_TAPE, entity.MediaKind_MEDIA_KIND_VOLUME, entity.MediaKind_MEDIA_KIND_DISC,
	}, mediaKinds([]string{"tape", "volume", "disc"}))
}
