package executor

import (
	"bytes"
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestWriteCompressionFreezesTheTargetChoiceWithTheSettingsLists(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t)
	_, err := exe.settings.Compression.Save(ctx, &entity.CompressionSettings{
		ExcludedExtensions: &entity.ExtensionList{Extensions: []string{"log"}},
		OnlyExtensions:     &entity.ExtensionList{Extensions: []string{"txt", "log"}},
	})
	require.NoError(t, err)
	choice := func(enabled bool) *entity.CompressionOptions {
		return &entity.CompressionOptions{Enabled: proto.Bool(enabled), Algorithm: proto.String("lz4"),
			Level: entity.CompressionLevel_COMPRESSION_LEVEL_BETTER.Enum(), Workers: proto.Uint32(3)}
	}

	// Nothing defers to the device: a missing or incomplete choice is rejected.
	incomplete := choice(true)
	incomplete.Workers = nil
	invalid := choice(true)
	invalid.Workers = proto.Uint32(0)
	for _, options := range []*entity.CompressionOptions{nil, {}, incomplete, invalid} {
		require.Error(t, validateWriteCompression(options))
	}

	require.NoError(t, validateWriteCompression(choice(true)))

	// Off writes as is; on freezes the target's stream options and the saved extension lists.
	off, err := exe.writeCompression(ctx, choice(false))
	require.NoError(t, err)
	require.Nil(t, off)
	on, err := exe.writeCompression(ctx, choice(true))
	require.NoError(t, err)
	require.Equal(t, compression.StreamOptions{Algorithm: compression.LZ4, Level: compression.LevelBetter, Workers: 3}, on.Stream)
	require.True(t, on.Rule.Content("a.txt", 8192))
	require.False(t, on.Rule.Content("a.log", 8192), "an extension in both lists is excluded")
	require.False(t, on.Rule.Content("a.csv", 8192), "the only list omits it")
	require.Equal(t, ".yatm.lz4", on.Suffix("a.txt", 8192))
}

func TestWriteAdmissionRejectsATargetWithoutCompression(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutor(t)
	_, err := CheckWriteTarget(&entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: "/dev/disk/by-id/ata-X", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.ErrorContains(t, err, "compression")
	report := &entity.InspectDeviceResponse{}
	exe.CheckTarWrite(ctx, report, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Identity: "ABC001", Name: "Checked", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(entity.TapeDefaultTarFormat(), "")})
	require.False(t, report.Writable)
	require.Contains(t, report.WriteDetail, "compression")
}

func TestTarFormatCompressesWhenItsTargetTurnsCompressionOn(t *testing.T) {
	// The admitted target, not a test hook, makes the new Tape file compressed.
	ctx := context.Background()
	_, backend, _, _ := tarFactoryFixture(t)
	target := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
	target.Compression = &entity.CompressionOptions{Enabled: proto.Bool(true),
		Algorithm: proto.String("zstd"), Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(),
		Workers: proto.Uint32(2)}
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, target))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "notes.txt", bytes.Repeat([]byte("compressible archive notes\n"), 2000))
	_, err = write.Finalize(ctx, nil)
	require.NoError(t, err)
	targets := write.(*tarFixtureWriteSession).targets
	require.Len(t, targets, 1)
	_, stored := targets[0].ref.Position()
	require.NotNil(t, stored, "a compressed Tape file's member records its stored size")
}
