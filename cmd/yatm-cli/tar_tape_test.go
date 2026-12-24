package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type stubDeviceSettingsService struct {
	entity.UnimplementedSettingsServiceServer
	value   *entity.DeviceSettings
	updated *entity.SettingsValue
}

func (s *stubDeviceSettingsService) Get(_ context.Context, request *entity.GetSettingsRequest) (*entity.GetSettingsResponse, error) {
	return &entity.GetSettingsResponse{Value: &entity.SettingsValue{Value: &entity.SettingsValue_Device{Device: s.value}}}, nil
}
func (s *stubDeviceSettingsService) Update(_ context.Context, request *entity.UpdateSettingsRequest) (*entity.UpdateSettingsResponse, error) {
	s.updated = proto.Clone(request.Value).(*entity.SettingsValue)
	return &entity.UpdateSettingsResponse{Value: request.Value}, nil
}

// testBuiltinCompression is the built-in choice the Device settings reply carries: off, Zstandard,
// the default level, four workers and frames of 16 MiB.
func testBuiltinCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled:   proto.Bool(false),
		Algorithm: proto.String("zstd"),
		Level:     entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(),
		Workers:   proto.Uint32(4),

		FrameSizeMib: proto.Uint32(16),
	}
}

func TestTarFormatSendsConcreteValuesWithoutLTFSInspection(t *testing.T) {
	tarDevice := func(options *entity.TarFormat) *entity.DeviceSettings {
		return &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{
			Tape: &entity.TapeDeviceSettings{DefaultFormat: proto.String("tar_pax_v1"), TarFormat: options},
		}}}}
	}
	fixed := entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED
	variable := entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE
	for name, test := range map[string]struct {
		saved *entity.DeviceSettings
		args  []string
		mode  entity.TapeRecordMode
		bytes uint32
	}{
		"unset uses built-in": {saved: &entity.DeviceSettings{}, mode: variable, bytes: 524288},
		"saved format only":   {saved: tarDevice(nil), mode: variable, bytes: 524288},
		"saved options":       {saved: tarDevice(&entity.TarFormat{RecordMode: &fixed, RecordBytes: proto.Uint32(1 << 20)}), mode: fixed, bytes: 1 << 20},
		"flag over saved":     {saved: tarDevice(&entity.TarFormat{RecordMode: &fixed, RecordBytes: proto.Uint32(1 << 20)}), args: []string{"--record-bytes=262144"}, mode: fixed, bytes: 262144},
		"flag over built-in":  {saved: &entity.DeviceSettings{}, args: []string{"--record-mode=fixed"}, mode: fixed, bytes: 524288},
	} {
		t.Run(name, func(t *testing.T) {
			// A selected device resolves the values from Settings before selecting any physical adapter.
			settings := &stubDeviceSettingsService{value: test.saved}
			var target, inspected *entity.ArchiveMediaTarget
			server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
				entity.RegisterSettingsServiceServer(server, settings)
				registerTestServices(server, &stubService{deviceInspect: func(_ context.Context, request *entity.InspectDeviceRequest) (*entity.InspectDeviceResponse, error) {
					inspected = proto.Clone(request.WriteTarget).(*entity.ArchiveMediaTarget)
					return &entity.InspectDeviceResponse{Writable: true}, nil
				}})
				entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(_ context.Context, request *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
					target = proto.Clone(request.Target).(*entity.ArchiveMediaTarget)
					return &entity.WriteArchiveMediaResponse{}, nil
				}})
			}, nil, nil)

			args := append([]string{"archive", "write", "tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tar Tape", "--confirm-format", "ABC123"}, test.args...)
			exit, _, stderr := executeTestCLI(server.URL, "", args...)
			require.Equal(t, exitSuccess, exit, stderr)
			for _, sent := range []*entity.ArchiveMediaTarget{target, inspected} {
				require.Equal(t, "tar_pax_v1", sent.GetProfile().GetTape().FormatName())
				require.Equal(t, test.mode, sent.GetProfile().GetTape().GetTar().GetRecordMode())
				require.Equal(t, test.bytes, sent.GetProfile().GetTape().GetTar().GetRecordBytes())
			}
			require.Equal(t, 1, recorder.count(entity.SettingsService_Get_FullMethodName))
			require.Equal(t, 1, recorder.count(entity.MediaService_InspectDevice_FullMethodName))
			require.Zero(t, recorder.count(entity.MediaService_Inspect_FullMethodName))
		})
	}
}

func TestTarFormatWithEveryValueGivenReadsNoSettings(t *testing.T) {
	var target *entity.ArchiveMediaTarget
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(_ context.Context, request *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
			target = proto.Clone(request.Target).(*entity.ArchiveMediaTarget)
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tar Tape",
		"--confirm-format", "ABC123", "--format", "tar_pax_v1", "--record-mode", "fixed", "--record-bytes", "65536",
		"--compression", "on", "--compression-algorithm", "lz4", "--compression-level", "best", "--compression-workers", "2", "--compression-frame-size", "8")
	require.Equal(t, exitSuccess, exit, stderr)
	require.True(t, proto.Equal(&entity.CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("lz4"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_BEST.Enum(), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(8),
	}, target.GetCompression()))
	require.Equal(t, entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, target.GetProfile().GetTape().GetTar().GetRecordMode())
	require.EqualValues(t, 65536, target.GetProfile().GetTape().GetTar().GetRecordBytes())
	require.Zero(t, recorder.count(entity.SettingsService_Get_FullMethodName))
}

func TestTapeFormatWithoutANameLeavesItToTheBarcode(t *testing.T) {
	// --name is optional: an empty name reaches the server, which names the new Tape after its barcode.
	var target *entity.ArchiveMediaTarget
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		registerTestServices(server, &stubService{})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(_ context.Context, request *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
			target = proto.Clone(request.Target).(*entity.ArchiveMediaTarget)
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123",
		"--confirm-format", "ABC123", "--format", "tar_pax_v1", "--record-mode", "fixed", "--record-bytes", "65536",
		"--compression", "off", "--compression-algorithm", "zstd", "--compression-level", "default", "--compression-workers", "1", "--compression-frame-size", "16")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "ABC123", target.GetIdentity())
	require.Empty(t, target.GetName())
}

func TestTarControlHelpNamesEncryptionRequirements(t *testing.T) {
	// Render the real parser's existing flags without resolving or operating a Tape.
	var stdout bytes.Buffer
	exit := run([]string{"archive", "write", "tape", "format", "--help"}, nil, &stdout, new(bytes.Buffer))

	// Tar writes always leave drive compression off; encryption belongs to the configured Tape script.
	require.Equal(t, exitSuccess, exit)
	help := strings.Join(strings.Fields(stdout.String()), " ")
	require.NotContains(t, help, "--hardware-compression")
	require.NotContains(t, help, "--hardware-encryption")
	require.NotContains(t, help, "--encryption-algorithm")
}

func TestRemovedTarFlagsFailBeforeDeviceAccess(t *testing.T) {
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) { registerTestServices(server, &stubService{}) }, nil, nil)
	for _, flag := range []string{"--hardware-encryption=true", "--hardware-encryption=false", "--encryption-algorithm=AES-256-GCM-128", "--hardware-compression=false"} {
		args := []string{"archive", "write", "tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tar Tape", "--confirm-format", "ABC123", "--format", "tar_pax_v1", flag}
		exit, _, stderr := executeTestCLI(server.URL, "", args...)
		require.Equal(t, exitUsage, exit, stderr)
	}
	require.Zero(t, recorder.count(entity.MediaService_InspectDevice_FullMethodName))
	require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
}

func TestTarAppendUsesExactRegisteredProfile(t *testing.T) {
	// A fuzzy name on the first catalog page cannot establish the required Tape identity.
	registered := &entity.Media{Id: 8, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC123", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}
	var target *entity.ArchiveMediaTarget
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}})
		registerTestServices(server, &stubService{mediaList: func(_ context.Context, request *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
			if request.GetList().GetAfterId() == 0 {
				return &entity.ListMediaResponse{Media: []*entity.Media{{Id: 4, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Name: "ABC123", Identity: "OTHER1"}}, HasMore: true}, nil
			}
			return &entity.ListMediaResponse{Media: []*entity.Media{registered}}, nil
		}})
		entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(_ context.Context, request *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
			target = proto.Clone(request.Target).(*entity.ArchiveMediaTarget)
			return &entity.WriteArchiveMediaResponse{}, nil
		}})
	}, nil, nil)

	// APPEND derives format from stored Media and sends no new FORMAT options.
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "append", "31", "--device", "/dev/nst0", "--barcode", "ABC123")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "tar_pax_v1", target.GetProfile().GetTape().FormatName())
	require.Empty(t, target.GetProfile().GetTape().GetTar().GetRecordMode())
	require.Nil(t, target.GetProfile().GetTape().GetTar().RecordBytes)
	require.Equal(t, 2, recorder.count(entity.MediaService_List_FullMethodName))
	require.Zero(t, recorder.count(entity.MediaService_Inspect_FullMethodName))
	require.Equal(t, 1, recorder.count(entity.SettingsService_Get_FullMethodName))
	require.True(t, proto.Equal(testBuiltinCompression(), target.GetCompression()))
}

func TestDeviceSettingsReplacementNeverInspectsHardware(t *testing.T) {
	// Replace the typed preference group through the existing Settings endpoint.
	settings := &stubDeviceSettingsService{value: &entity.DeviceSettings{}}
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) { entity.RegisterSettingsServiceServer(server, settings) }, nil, nil)
	filename := filepath.Join(t.TempDir(), "device.json")
	require.NoError(t, os.WriteFile(filename, []byte(`{"devices":[{"device":"inactive","tape":{"defaultFormat":"ltfs_v1","tarFormat":{"recordBytes":262144},"readOrder":"TAPE_READ_ORDER_AUTO"}}]}`), 0o600))

	// Inactive tar settings retain explicit options without any device RPC.
	exit, stdout, stderr := executeTestCLI(server.URL, "", "settings", "devices", "--device-json", filename)
	require.Equal(t, exitSuccess, exit, stderr)
	require.Contains(t, stdout, `"record_bytes":262144`)
	require.EqualValues(t, 262144, settings.updated.GetDevice().Devices[0].GetTape().TarFormat.GetRecordBytes())
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, settings.updated.GetDevice().Devices[0].GetTape().ReadOrder)
	require.Zero(t, recorder.count(entity.SettingsService_Get_FullMethodName))
	require.Equal(t, 1, recorder.count(entity.SettingsService_Update_FullMethodName))
	require.Len(t, recorder.calls, 1)
}

func TestDeviceSettingsReplacementAcceptsEchoedBuiltinReadParameters(t *testing.T) {
	// The read output carries the server's built-in sets; replacing with that output is accepted, and the server drops them.
	builtin := []*entity.TapeReadParameters{{AppliesTo: &entity.TapeReadApplicability{DensityCode: proto.Uint32(0x58)},
		Geometry: &entity.TapeReadGeometry{NominalWraps: proto.Uint32(80)}, SourceReference: "built-in"}}
	settings := &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinReadParameters: builtin}}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) { entity.RegisterSettingsServiceServer(server, settings) }, nil, nil)
	exit, stdout, stderr := executeTestCLI(server.URL, "", "settings", "devices")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Contains(t, stdout, `"builtin_read_parameters"`)
	filename := filepath.Join(t.TempDir(), "device.json")
	require.NoError(t, os.WriteFile(filename, []byte(stdout), 0o600))
	exit, _, stderr = executeTestCLI(server.URL, "", "settings", "devices", "--device-json", filename)
	require.Equal(t, exitSuccess, exit, stderr)
	require.True(t, proto.Equal(builtin[0], settings.updated.GetDevice().BuiltinReadParameters[0]))
}

func TestDeviceSettingsRoundTripCompressionAndEchoedBuiltin(t *testing.T) {
	// A device's compression fields survive the read and replace round trip, and the echoed built-in values are accepted.
	builtin := &entity.CompressionOptions{
		Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(8), FrameSizeMib: proto.Uint32(16),
	}
	settings := &stubDeviceSettingsService{value: &entity.DeviceSettings{BuiltinCompression: builtin, Devices: []*entity.DeviceConfig{{
		Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{Compression: &entity.CompressionOptions{
			Enabled: proto.Bool(true), Algorithm: proto.String("lz4"), FrameSizeMib: proto.Uint32(4),
		}}},
	}}}}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) { entity.RegisterSettingsServiceServer(server, settings) }, nil, nil)
	exit, stdout, stderr := executeTestCLI(server.URL, "", "settings", "devices")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Contains(t, stdout, `"builtin_compression"`)
	filename := filepath.Join(t.TempDir(), "device.json")
	require.NoError(t, os.WriteFile(filename, []byte(stdout), 0o600))
	exit, _, stderr = executeTestCLI(server.URL, "", "settings", "devices", "--device-json", filename)
	require.Equal(t, exitSuccess, exit, stderr)
	updated := settings.updated.GetDevice()
	require.True(t, proto.Equal(builtin, updated.BuiltinCompression))
	require.True(t, proto.Equal(settings.value.Devices[0], updated.Devices[0]))
	require.Nil(t, updated.Devices[0].GetTape().Compression.Level)
}

type stubReadRestoreService struct {
	entity.UnimplementedRestoreJobServiceServer
	target       *entity.ReadMediaTarget
	withoutMedia bool
}

func (s *stubReadRestoreService) RestoreMedia(_ context.Context, request *entity.RestoreMediaRequest) (*entity.RestoreMediaResponse, error) {
	s.target, s.withoutMedia = proto.Clone(request.Target).(*entity.ReadMediaTarget), request.WithoutMedia
	return &entity.RestoreMediaResponse{}, nil
}

func TestTapeReadsNameOnlyTheDevice(t *testing.T) {
	// The server identifies the loaded Tape; the request carries no Media choice or expectation.
	restore := &stubReadRestoreService{}
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterRestoreJobServiceServer(server, restore)
	}, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "restore", "run", "tape", "31", "--device", " drive ")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "drive", restore.target.GetDevice())
	require.Zero(t, restore.target.ExpectedMediaId)
	require.Nil(t, restore.target.ExpectedProfile)
	require.Len(t, recorder.calls, 1)
	require.Zero(t, recorder.count(entity.MediaService_Inspect_FullMethodName))

	// The Media hint is gone.
	exit, _, _ = executeTestCLI("http://127.0.0.1:1", "", "restore", "run", "tape", "31", "--device", "drive", "--media-id", "8")
	require.Equal(t, exitUsage, exit)
}

func TestRestoreWithoutMediaNamesNoTarget(t *testing.T) {
	restore := &stubReadRestoreService{}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterRestoreJobServiceServer(server, restore)
	}, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "restore", "run", "without-media", "31")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Nil(t, restore.target)
	require.True(t, restore.withoutMedia)
}

func TestDiscReadsNameOnlyTheDevice(t *testing.T) {
	restore := &stubReadRestoreService{}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterRestoreJobServiceServer(server, restore)
	}, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "restore", "run", "disc", "31", "--device", " /dev/sr0 ")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "/dev/sr0", restore.target.GetDevice())
	require.Zero(t, restore.target.ExpectedMediaId)

	// The device is mandatory.
	for _, args := range [][]string{
		{"restore", "run", "disc", "31"},
		{"restore", "run", "disc", "31", "--device", " "},
	} {
		exit, _, _ = executeTestCLI("http://127.0.0.1:1", "", args...)
		require.Equal(t, exitUsage, exit, args)
	}
}

func TestTarWritePreflightFollowsServerVerdict(t *testing.T) {
	for _, operation := range []string{"format", "append"} {
		for _, test := range []struct {
			name, detail string
			allowed      bool
		}{
			{name: "writable", allowed: true},
			{name: "optional diagnostic failure", detail: "Optional serial query is unsupported", allowed: true},
			{name: "device unavailable", detail: "Tape device is unavailable: Tape device is in use"},
			{name: "Media rejected", detail: "Tape already exists in the Library; delete its Media metadata explicitly before formatting"},
		} {
			t.Run(operation+"/"+test.name, func(t *testing.T) {
				// The server answers the exact requested write; the CLI applies no diagnostic allowlist of its own.
				var requested *entity.InspectDeviceRequest
				service := &stubService{
					mediaList: func(context.Context, *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
						return &entity.ListMediaResponse{Media: []*entity.Media{{Id: 8, Identity: "ABC123", Kind: entity.MediaKind_MEDIA_KIND_TAPE,
							Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}}}, nil
					},
					deviceInspect: func(_ context.Context, request *entity.InspectDeviceRequest) (*entity.InspectDeviceResponse, error) {
						requested = proto.Clone(request).(*entity.InspectDeviceRequest)
						reply := &entity.InspectDeviceResponse{Writable: test.allowed}
						if test.allowed {
							reply.Detail = test.detail
						} else {
							reply.WriteDetail = test.detail
						}
						return reply, nil
					},
				}
				server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
					registerTestServices(server, service)
					entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: &entity.DeviceSettings{}})
					entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(context.Context, *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
						return &entity.WriteArchiveMediaResponse{}, nil
					}})
				}, nil, nil)

				// The leased server receives usable requests once; physical blockers never submit writes.
				args := []string{"archive", "write", "tape", operation, "31", "--device", "/dev/nst0", "--barcode", "ABC123", "--format", "tar_pax_v1"}
				if operation == "format" {
					args = append(args, "--name", "Tar Tape", "--confirm-format", "ABC123")
				}
				exit, _, stderr := executeTestCLI(server.URL, "", args...)
				require.Equal(t, 1, recorder.count(entity.MediaService_InspectDevice_FullMethodName))
				require.Equal(t, "/dev/nst0", requested.GetWriteTarget().GetDevice())
				require.Equal(t, "ABC123", requested.GetWriteTarget().GetIdentity())
				require.Equal(t, "tar_pax_v1", requested.GetWriteTarget().GetProfile().GetTape().FormatName())
				if operation == "format" {
					require.Equal(t, entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, requested.GetWriteTarget().GetProfile().GetTape().GetTar().GetRecordMode())
					require.EqualValues(t, 524288, requested.GetWriteTarget().GetProfile().GetTape().GetTar().GetRecordBytes())
				}
				require.Equal(t, operation == "format", requested.GetWriteTarget().GetMode() == entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT)
				if test.allowed {
					require.Equal(t, exitSuccess, exit, stderr)
					require.Equal(t, 1, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
				} else {
					require.Equal(t, exitUsage, exit)
					require.Contains(t, stderr, test.detail)
					require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
				}
			})
		}
	}
}

func TestArchiveWriteSendsConcreteCompression(t *testing.T) {
	zstd, lz4 := "zstd", "lz4"
	better, best := entity.CompressionLevel_COMPRESSION_LEVEL_BETTER, entity.CompressionLevel_COMPRESSION_LEVEL_BEST
	saved := &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression(), Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{
		Tape: &entity.TapeDeviceSettings{Compression: &entity.CompressionOptions{Enabled: proto.Bool(true), Level: &better, FrameSizeMib: proto.Uint32(4)}},
	}}}}
	unsaved := &entity.DeviceSettings{BuiltinCompression: testBuiltinCompression()}
	choice := func(enabled bool, algorithm string, level entity.CompressionLevel, workers, frame uint32) *entity.CompressionOptions {
		return &entity.CompressionOptions{Enabled: proto.Bool(enabled), Algorithm: &algorithm, Level: &level, Workers: proto.Uint32(workers), FrameSizeMib: proto.Uint32(frame)}
	}
	def := entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT
	registered := &entity.Media{Id: 8, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC123", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}
	volume := []string{"volume", "append", "7", "--device", "/dev/disk/by-id/ata-A"}
	format := []string{"tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123", "--name", "Tape", "--confirm-format", "ABC123", "--format", "tar_pax_v1"}
	appendTape := []string{"tape", "append", "31", "--device", "/dev/nst0", "--barcode", "ABC123"}
	discBurn := []string{"disc", "7", "--device", "/dev/sr0"}
	complete := []string{"--compression", "on", "--compression-algorithm", "lz4", "--compression-level", "best", "--compression-workers", "3", "--compression-frame-size", "2"}
	for name, test := range map[string]struct {
		settings *entity.DeviceSettings
		args     []string
		want     *entity.CompressionOptions
		reads    int
	}{
		"format uses the device's saved choice":    {saved, format, choice(true, zstd, better, 4, 4), 1},
		"format uses the built-in choice":          {unsaved, format, choice(false, zstd, def, 4, 16), 1},
		"format flags win":                         {saved, append(slices.Clone(format), "--compression", "off", "--compression-algorithm", "lz4", "--compression-workers", "9", "--compression-frame-size", "128"), choice(false, lz4, better, 9, 128), 1},
		"append uses the device's saved choice":    {saved, appendTape, choice(true, zstd, better, 4, 4), 1},
		"append flags win":                         {saved, append(slices.Clone(appendTape), "--compression-level", "best"), choice(true, zstd, best, 4, 4), 1},
		"volume starts off with built-in values":   {saved, volume, choice(false, zstd, def, 4, 16), 1},
		"volume flags win":                         {saved, append(slices.Clone(volume), "--compression", "on", "--compression-level", "best"), choice(true, zstd, best, 4, 16), 1},
		"complete flags read no settings (volume)": {saved, append(slices.Clone(volume), "--compression", "on", "--compression-algorithm", "lz4", "--compression-level", "best", "--compression-workers", "3", "--compression-frame-size", "2"), choice(true, lz4, best, 3, 2), 0},
		"disc starts off with built-in values":     {saved, discBurn, choice(false, zstd, def, 4, 16), 1},
		"disc flags win":                           {saved, append(slices.Clone(discBurn), "--no-read-back", "--compression", "on", "--compression-level", "best"), choice(true, zstd, best, 4, 16), 1},
		"complete flags read no settings (disc)":   {saved, append(append(slices.Clone(discBurn), "--no-read-back"), complete...), choice(true, lz4, best, 3, 2), 0},
		"complete flags read no settings (append)": {saved, append(slices.Clone(appendTape), "--compression", "off", "--compression-algorithm", "lz4", "--compression-level", "best", "--compression-workers", "3", "--compression-frame-size", "2"), choice(false, lz4, best, 3, 2), 0},
	} {
		t.Run(name, func(t *testing.T) {
			var sent *entity.CompressionOptions
			server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) {
				entity.RegisterSettingsServiceServer(server, &stubDeviceSettingsService{value: test.settings})
				registerTestServices(server, &stubService{
					mediaList: func(context.Context, *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
						return &entity.ListMediaResponse{Media: []*entity.Media{registered}}, nil
					},
					deviceInspect: func(context.Context, *entity.InspectDeviceRequest) (*entity.InspectDeviceResponse, error) {
						return &entity.InspectDeviceResponse{Writable: true}, nil
					},
				})
				entity.RegisterArchiveJobServiceServer(server, &stubArchiveJobService{writeMedia: func(_ context.Context, request *entity.WriteArchiveMediaRequest) (*entity.WriteArchiveMediaResponse, error) {
					sent = proto.Clone(request.Target.GetCompression()).(*entity.CompressionOptions)
					return &entity.WriteArchiveMediaResponse{}, nil
				}})
			}, nil, nil)
			exit, _, stderr := executeTestCLI(server.URL, "", append([]string{"archive", "write"}, test.args...)...)
			require.Equal(t, exitSuccess, exit, stderr)
			require.True(t, proto.Equal(test.want, sent), sent.String())
			require.Equal(t, test.reads, recorder.count(entity.SettingsService_Get_FullMethodName))
		})
	}
}

func TestArchiveWriteRejectsInvalidCompressionNumbers(t *testing.T) {
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) { registerTestServices(server, &stubService{}) }, nil, nil)
	for _, flag := range [][]string{{"--compression-workers", "0"}, {"--compression-workers", "257"}, {"--compression-frame-size", "0"}, {"--compression-frame-size", "129"}} {
		for _, command := range [][]string{{"volume", "append", "7", "--device", "/dev/disk/by-id/ata-A"}, {"volume", "format", "7", "--device", "/dev/disk/by-id/ata-A", "--confirm-format", "/dev/disk/by-id/ata-A"}, {"disc", "7", "--device", "/dev/sr0"}} {
			exit, _, stderr := executeTestCLI(server.URL, "", append(append([]string{"archive", "write"}, command...), flag...)...)
			require.Equal(t, exitUsage, exit, stderr)
			require.Contains(t, stderr, strings.TrimPrefix(flag[0], "--"))
		}
	}
	require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
}

func TestTarFormatRejectsARecordSizeAboveTheLimit(t *testing.T) {
	server, recorder := newGRPCWebTestServer(t, func(server *grpc.Server) { registerTestServices(server, &stubService{}) }, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "archive", "write", "tape", "format", "31", "--device", "/dev/nst0", "--barcode", "ABC123",
		"--confirm-format", "ABC123", "--format", "tar_pax_v1", "--record-mode", "variable", "--record-bytes", "8388608")
	require.Equal(t, exitUsage, exit, stderr)
	require.Contains(t, stderr, "4194304")
	require.Zero(t, recorder.count(entity.ArchiveJobService_WriteMedia_FullMethodName))
}
