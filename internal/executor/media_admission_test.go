package executor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// openRead opens a read Session through the Job admission bound to backend's attempt, passing the
// registered Media's name as a Job does after it identified the Media.
func openRead(ctx context.Context, backend *attemptFixture, target *entity.ReadMediaTarget) (mediapkg.ReadSession, error) {
	b := backend
	var name string
	if b.executor.lib != nil {
		if stored, err := b.executor.lib.GetMedia(ctx, target.GetExpectedMediaId()); err == nil {
			name = stored.Name
		}
	}

	// A Tape's or Disc's attempt identifies it once while holding its drive, as the Restore and Scan
	// runners do.
	var identified *devicepkg.Identification
	if target.Kind == entity.MediaKind_MEDIA_KIND_TAPE {
		device := strings.TrimSpace(target.Device)
		var err error
		if identified, err = b.executor.IdentifyDevice(ctx, b.jobID, entity.MediaKind_MEDIA_KIND_TAPE, device, nil, nil); err != nil {
			return nil, err
		}
	}
	if target.Kind == entity.MediaKind_MEDIA_KIND_DISC && strings.TrimSpace(target.Device) != "" {
		device := strings.TrimSpace(target.Device)
		var err error
		if identified, err = b.executor.IdentifyDevice(ctx, b.jobID, entity.MediaKind_MEDIA_KIND_DISC, device, nil, nil); err != nil {
			return nil, err
		}
	}
	return b.executor.OpenReadSession(ctx, b.jobID, b.logger, b.mediaWait, target, name, identified)
}

// openWrite opens a write Session through the Job admission bound to backend's attempt. Its buffer is so
// small that the Tape gets a file as soon as it is written.
func openWrite(ctx context.Context, backend *attemptFixture, target *entity.ArchiveMediaTarget) (mediapkg.WriteSession, error) {
	b := backend
	return b.executor.OpenWriteSession(ctx, b.jobID, b.logger, b.mediaWait, target, func(a *mediapkg.Attempt) { a.Buffer = 512 })
}

func TestLTFSFormatRefusesDriveWithoutLTO5Density(t *testing.T) {
	for _, test := range []struct {
		name      string
		densities []byte
		refused   bool
	}{
		{name: "LTO-4 drive", densities: []byte{0x44, 0x46}, refused: true},
		{name: "LTO-5 drive", densities: []byte{0x44, 0x46, 0x58}},
		{name: "unknown densities"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The leased passive report decides before any LTFS script; unknown support stays allowed.
			exe := setupTestExecutor(t)
			require.NoError(t, exe.lib.AutoMigrate())
			fixture := tapetest.NewDrive()
			fixture.SupportedDensities = test.densities
			marker := filepath.Join(t.TempDir(), "script")
			exe.UseTapes(devicepkg.TapeScripts{ReadInfo: writeExecutorTestScript(t, "identity", `: > "`+marker+`"; exit 1`)}, fixture)
			require.NoError(t, exe.beginAttempt(1, func(error) {}))
			t.Cleanup(func() { exe.endAttempt(1) })
			backend := exe.newAttemptFixture(1, nil, nil)
			_, err := openWrite(t.Context(), backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Name: "Test Tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")})
			require.Error(t, err)
			require.Equal(t, fixture.Opens, fixture.Closes)
			require.Zero(t, fixture.Writes)
			require.Zero(t, fixture.Unloads, "the passive density check never unloads")
			if test.refused {
				require.ErrorContains(t, err, "does not support LTFS (needs LTO-5 or later)")
				require.NoFileExists(t, marker)
				return
			}
			require.ErrorContains(t, err, "read tape info failed")
			require.FileExists(t, marker)
		})
	}
}

func TestTapeAndVolumeTargetsNeverSelectDiscMedia(t *testing.T) {
	// A Tape or Volume target never selects a registered Disc by its identity.
	exe := setupTestExecutor(t)
	require.NoError(t, exe.lib.AutoMigrate())
	identity := "4f1c0a2b3c4d5e6f"
	_, err := exe.lib.CreateMedia(t.Context(), &library.Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Name: "Disc", Profile: entity.NewDiscProfile("BACKUP")})
	require.NoError(t, err)

	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })
	backend := exe.newAttemptFixture(1, nil, nil)
	for _, target := range []*entity.ArchiveMediaTarget{
		&entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Compression: offCompression(), Device: "/dev/disk/by-id/ata-X", Identity: identity, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND},
		&entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: identity, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND},
	} {
		_, err = openWrite(t.Context(), backend, target)
		require.Error(t, err)
	}
}

// offCompression is the concrete Compression choice of a write that compresses nothing.
func offCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(1), FrameSizeMib: proto.Uint32(16),
	}
}

func TestCheckDeviceConfigured(t *testing.T) {
	exe := New(nil, nil, nil, []string{"/dev/nst0"}, Paths{Work: t.TempDir()}, Scripts{}, nil)
	require.NoError(t, exe.CheckDeviceConfigured(entity.MediaKind_MEDIA_KIND_TAPE, "/dev/nst0"))
	require.EqualError(t, exe.CheckDeviceConfigured(entity.MediaKind_MEDIA_KIND_TAPE, "/dev/nst9"), `invalid request: Tape device is not configured, device="/dev/nst9"`)
	require.EqualError(t, exe.CheckDeviceConfigured(entity.MediaKind_MEDIA_KIND_DISC, "/dev/sr0"), `invalid request: Disc device is not configured, device="/dev/sr0"`)

	// A Hard disk is checked under its lease when it is read.
	require.NoError(t, exe.CheckDeviceConfigured(entity.MediaKind_MEDIA_KIND_VOLUME, "/dev/disk/by-id/any"))
}
