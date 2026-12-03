package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type scanCommandServer struct {
	entity.UnimplementedScanJobServiceServer
	create atomic.Pointer[entity.CreateScanJobRequest]
	apply  atomic.Pointer[entity.ApplyScanJobRequest]
}

func (s *scanCommandServer) Create(_ context.Context, request *entity.CreateScanJobRequest) (*entity.CreateScanJobResponse, error) {
	s.create.Store(request)
	return &entity.CreateScanJobResponse{Job: &entity.Job{Id: 3, Kind: entity.JobKind_JOB_KIND_SCAN}}, nil
}

func (s *scanCommandServer) Apply(_ context.Context, request *entity.ApplyScanJobRequest) (*entity.ApplyScanJobResponse, error) {
	s.apply.Store(request)
	return &entity.ApplyScanJobResponse{}, nil
}

// scanDevices configures one Tape and one Disc drive for the CLI's device lookup.
func scanDevices() *stubService {
	return &stubService{deviceList: func(context.Context, *entity.ListDevicesRequest) (*entity.ListDevicesResponse, error) {
		return &entity.ListDevicesResponse{Devices: []*entity.DeviceSummary{
			{Device: "/dev/nst0", Kind: entity.DeviceKind_DEVICE_KIND_TAPE}, {Device: "/dev/sr0", Kind: entity.DeviceKind_DEVICE_KIND_DISC},
			{Device: "/dev/disk/by-id/ata-A", Kind: entity.DeviceKind_DEVICE_KIND_VOLUME},
		}}, nil
	}}
}

func TestScanMediaNamesTheDeviceByItsConfiguredKind(t *testing.T) {
	// Exercise the shipped parser and transport without starting any physical operation.
	scan := &scanCommandServer{}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterScanJobServiceServer(server, scan)
		entity.RegisterMediaServiceServer(server, scanDevices())
	}, nil, nil)

	// One --device flag yields a Tape or Disc source by the configured device's kind.
	exit, _, stderr := executeTestCLI(server.URL, "", "scan", "media", "--device", " /dev/nst0 ", "--priority", "2")
	require.Equal(t, exitSuccess, exit, stderr)
	spec := scan.create.Load().Spec
	require.Equal(t, "/dev/nst0", spec.GetTarget().GetDevice())
	require.EqualValues(t, 2, scan.create.Load().Priority)
	require.Equal(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED, spec.SignaturePolicy)
	require.Equal(t, entity.ScanResultPolicy_SCAN_RESULT_POLICY_UNSPECIFIED, spec.ResultPolicy)
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/sr0", "--preview-policy", "missing-only")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, "/dev/sr0", scan.create.Load().Spec.GetTarget().GetDevice())
	require.Equal(t, entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY, scan.create.Load().Spec.PreviewPolicy)

	// A Volume is named by its UUID and alone takes a signature policy.
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/disk/by-id/ata-A", "--script-group", "ext4", "--signature", "known-only", "--no-signature-cache")
	require.Equal(t, exitSuccess, exit, stderr)
	spec = scan.create.Load().Spec
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, spec.GetTarget().GetKind())
	require.Equal(t, "/dev/disk/by-id/ata-A", spec.GetTarget().GetDevice())
	require.Equal(t, "ext4", spec.GetTarget().GetScriptGroup())
	require.Equal(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY, spec.SignaturePolicy)
	require.False(t, spec.GetWriteSignatureCache())
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/disk/by-id/ata-A", "--force-rehash")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ, scan.create.Load().Spec.SignaturePolicy)

	// A Tape drive cannot generate Previews; the CLI refuses before creating anything.
	created := scan.create.Load()
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/nst0", "--preview-policy", "missing-only")
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "cannot generate Previews")
	require.Same(t, created, scan.create.Load(), "nothing is created")

	// A Tape is read completely, so it takes no signature policy or Script group.
	for _, extra := range [][]string{{"--signature", "fill-missing"}, {"--force-rehash"}, {"--script-group", "ext4"}} {
		exit, _, _ = executeTestCLI(server.URL, "", append([]string{"scan", "media", "--device", "/dev/nst0"}, extra...)...)
		require.Equal(t, exitUsage, exit, extra)
	}

	// A device that is not configured is a usage error naming the configured ones.
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/other")
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "/dev/nst0, /dev/sr0, /dev/disk/by-id/ata-A")
}

func TestScanApplyMapsEachChoice(t *testing.T) {
	scan := &scanCommandServer{}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterScanJobServiceServer(server, scan)
	}, nil, nil)
	exit, _, stderr := executeTestCLI(server.URL, "", "scan", "apply", "3")
	require.Equal(t, exitSuccess, exit, stderr)
	require.True(t, proto3Empty(scan.apply.Load()), "no choice is sent unless given")
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "apply", "3", "--changed", "take", "--likely-damaged", "damaged", "--vanished", "missing")
	require.Equal(t, exitSuccess, exit, stderr)
	request := scan.apply.Load()
	require.EqualValues(t, 3, request.Id)
	require.Equal(t, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, request.Changed)
	require.Equal(t, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, request.LikelyDamaged)
	require.Equal(t, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING, request.Vanished)
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "apply", "3", "--vanished", "remove", "--changed", "damaged", "--unread", "unreadable")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE, scan.apply.Load().Unread)
	require.Equal(t, entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE, scan.apply.Load().Vanished)
	require.Equal(t, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, scan.apply.Load().Changed)
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "apply", "3", "--unread", "keep")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Equal(t, entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP, scan.apply.Load().Unread)
}

// proto3Empty reports a request that carries only its Job ID.
func proto3Empty(request *entity.ApplyScanJobRequest) bool {
	return request.Changed == 0 && request.LikelyDamaged == 0 && request.Vanished == 0 && request.Unread == 0
}

func TestScanMediaSendsTheValuesOfATapeWithoutARecord(t *testing.T) {
	// The key comes from a file or stdin, without its line ending, and never reaches the output.
	scan := &scanCommandServer{}
	server, _ := newGRPCWebTestServer(t, func(server *grpc.Server) {
		entity.RegisterScanJobServiceServer(server, scan)
		entity.RegisterMediaServiceServer(server, scanDevices())
	}, nil, nil)
	key := "v1:" + strings.Repeat("ab", 32)
	keyFile := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(keyFile, []byte(key+"\n"), 0o600))
	exit, stdout, stderr := executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/nst0",
		"--format", "tar_pax_v1", "--record-mode", "fixed", "--record-bytes", "262144", "--key-file", keyFile)
	require.Equal(t, exitSuccess, exit, stderr)
	require.NotContains(t, stdout+stderr, key)
	tape := scan.create.Load().Spec.GetTarget().GetProfile().GetTape()
	require.Equal(t, entity.TapeFormatTarPAXV1, tape.FormatName())
	require.Equal(t, entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, tape.GetTar().GetRecordMode())
	require.EqualValues(t, 262144, tape.GetTar().GetRecordBytes())
	require.Equal(t, key, tape.GetEncryptionKey())

	// An LTFS key is optional and may come from stdin.
	exit, _, stderr = executeTestCLI(server.URL, key+"\r\n", "scan", "media", "--device", "/dev/nst0", "--format", "ltfs_v1", "--key-file", "-")
	require.Equal(t, exitSuccess, exit, stderr)
	tape = scan.create.Load().Spec.GetTarget().GetProfile().GetTape()
	require.Equal(t, entity.TapeFormatLTFSV1, tape.FormatName())
	require.Nil(t, tape.GetTar())
	require.Equal(t, key, tape.GetEncryptionKey())
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/nst0", "--format", "ltfs_v1")
	require.Equal(t, exitSuccess, exit, stderr)
	require.Empty(t, scan.create.Load().Spec.GetTarget().GetProfile().GetTape().GetEncryptionKey())

	// A Disc drive takes none of them.
	exit, _, stderr = executeTestCLI(server.URL, "", "scan", "media", "--device", "/dev/sr0", "--format", "ltfs_v1")
	require.Equal(t, exitUsage, exit)
	require.Contains(t, stderr, "only to a Tape drive")
}

func TestScanMediaAndApplyRejectInvalidArgumentsBeforeTransport(t *testing.T) {
	for _, args := range [][]string{
		{"scan", "media", "--device", "/dev/nst0", "--key-file", "-"},
		{"scan", "media", "--device", "/dev/nst0", "--record-mode", "fixed"},
		{"scan", "media", "--device", "/dev/nst0", "--format", "tar_pax_v1", "--record-mode", "fixed"},
		{"scan", "media", "--device", "/dev/nst0", "--format", "ltfs_v1", "--record-bytes", "262144"},
		{"scan", "media"},
		{"scan", "media", "--device", "/dev/nst0", "--uuid", "139a1d3d-a54a-4b9b-8ee9-9f103f01d6b6"},
		{"scan", "media", "7"},
		{"scan", "media", "--device", "/dev/nst0", "--result", "inventory"},
		{"scan", "create", "--media-id", "7"},
		{"scan", "create", "--location-id", "4", "--result", "verify"},
		{"scan", "run", "3", "--device", "/dev/nst0"},
		{"scan", "apply", "0"},
		{"scan", "apply", "3", "--changed", "keep"},
		{"verify", "create", "7"},
	} {
		exit, _, _ := executeTestCLI("http://127.0.0.1:1", "", args...)
		require.Equal(t, exitUsage, exit, args)
	}
}
