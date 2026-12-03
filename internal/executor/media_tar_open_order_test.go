package executor

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func TestTarWriteOpensTheDeviceInTheOrderOfItsMode(t *testing.T) {
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)

	// FORMAT initializes the partition, assigns the barcode and runs the script before the label.
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	require.Equal(t, []string{"load", "mode", "rewind", "mode", "script", "mode", "rewind"}, fixture.SecurityEvents)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	require.NotNil(t, stored)

	// APPEND loads once, runs the script and then verifies the tail.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	fixture.SecurityEvents = nil
	appended, err := newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001",
		Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND,
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"load", "script", "mode", "rewind", "read", "read", "read"}, fixture.SecurityEvents)
	_, err = appended.Finalize(ctx, nil)
	require.NoError(t, err)
}
