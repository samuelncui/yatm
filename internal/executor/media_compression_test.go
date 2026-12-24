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
			Level: entity.CompressionLevel_COMPRESSION_LEVEL_BETTER.Enum(), Workers: proto.Uint32(3), FrameSizeMib: proto.Uint32(4)}
	}

	// Nothing defers to the device: a missing or incomplete choice is rejected.
	incomplete, unframed := choice(true), choice(false)
	incomplete.Workers, unframed.FrameSizeMib = nil, nil
	invalid, tooLarge := choice(true), choice(false)
	invalid.Workers, tooLarge.FrameSizeMib = proto.Uint32(0), proto.Uint32(129)
	for _, options := range []*entity.CompressionOptions{nil, {}, incomplete, unframed, invalid, tooLarge} {
		require.Error(t, validateWriteCompression(options))
	}

	require.NoError(t, validateWriteCompression(choice(true)))

	// Off compresses no file and keeps the workers and frame size a tar write uses, for its Zstandard frames;
	// on freezes the target's stream options and the saved extension lists.
	off, err := exe.writeCompression(ctx, choice(false))
	require.NoError(t, err)
	require.Equal(t, compression.StreamOptions{Algorithm: compression.Zstd, Workers: 3, FrameBytes: 4 << 20}, off.Stream)
	require.False(t, off.Rule.Content("a.txt", 8192))
	require.Empty(t, off.Suffix("a.txt", 8192))
	on, err := exe.writeCompression(ctx, choice(true))
	require.NoError(t, err)
	require.Equal(t, compression.StreamOptions{Algorithm: compression.LZ4, Level: compression.LevelBetter, Workers: 3, FrameBytes: 4 << 20}, on.Stream)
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

func TestTarFormatWritesTheTargetsFrameSize(t *testing.T) {
	// The admitted target, not a test hook, chooses the frames of the new Tape file, and Compression off keeps
	// its frame size.
	for _, enabled := range []bool{false, true} {
		ctx := context.Background()
		_, backend, fixture, _ := tarFactoryFixture(t)
		target := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
		target.Compression = &entity.CompressionOptions{Enabled: proto.Bool(enabled), Algorithm: proto.String("lz4"),
			Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(2)}
		write, err := newTarFixtureWriteSession(openWrite(ctx, backend, target))
		require.NoError(t, err)
		tarWriteFixtureMember(t, write, "notes.txt", bytes.Repeat([]byte("compressible archive notes\n"), 200000))
		_, err = write.Finalize(ctx, nil)
		require.NoError(t, err)
		position, stored := write.(*tarFixtureWriteSession).targets[0].ref.Position()
		require.NotNil(t, stored, "every member records its stored size")
		algorithm, format := "", compression.Zstd
		if enabled {
			algorithm, format = "lz4", compression.LZ4
		}
		require.Equal(t, algorithm, position.GetMetadata().GetCompression())

		var tape []byte
		for _, record := range fixture.Records {
			tape = append(tape, record.Data...)
		}
		frame, err := compression.NewFrameReader(bytes.NewReader(tape)).Next()
		require.NoError(t, err)
		require.Equal(t, format, frame.Algorithm)
		require.EqualValues(t, 2<<20, frame.ContentSize)
	}
}

func TestTarFormatRecordSizeLimits(t *testing.T) {
	// The request check accepts at most 4 MiB, and the write then fails on a size the drive does not take
	// instead of shrinking it.
	target := tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)
	target.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(4<<20 + 512)
	_, err := CheckWriteTarget(target)
	require.ErrorIs(t, err, ErrInvalidRequest)
	require.ErrorContains(t, err, "4194304")
	target.Profile.GetTape().GetTar().RecordBytes = proto.Uint32(4 << 20)
	_, err = CheckWriteTarget(target)
	require.NoError(t, err)

	_, backend, fixture, _ := tarFactoryFixture(t) // its block limits end at 8 KiB
	_, err = openWrite(context.Background(), backend, target)
	require.ErrorContains(t, err, "block limits")
	require.Zero(t, fixture.Writes)
	require.Empty(t, fixture.Records)
	require.Equal(t, fixture.Opens, fixture.Closes)
}
