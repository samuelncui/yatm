package executor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestTarWritesForceDriveCompressionOffAndRestore(t *testing.T) {
	// A drive left with compression enabled writes every tar record uncompressed, then gets its controls back.
	ctx := context.Background()
	exe, backend, fixture, jobID := tarFactoryFixture(t)
	fixture.Mode[18], fixture.Mode[46] = 0xc0, 1
	original := append([]byte(nil), fixture.Mode...)
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	data := bytes.Repeat([]byte("uncompressed source\n"), 500)
	tarWriteFixtureMember(t, write, "first.bin", data)
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, fixture.WriteCompression)
	require.NotContains(t, fixture.WriteCompression, true, "FORMAT writes with drive compression off")
	require.Equal(t, original, fixture.Mode)
	var member *tarFixtureFile
	require.NoError(t, tarFixtureInventory(write, result, ctx, func(value *tarFixtureFile) error { member = value; return nil }))
	require.NotNil(t, member)
	stored, err := exe.Lib().CreateMedia(ctx, &library.Media{
		Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile,
	})
	require.NoError(t, err)

	// APPEND turns compression off again only for its writes and restores it afterwards.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	fixture.WriteCompression = nil
	appendSession, err := newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
	require.NoError(t, err)
	tarWriteFixtureMember(t, appendSession, "later.txt", []byte("another file"))
	_, err = appendSession.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, fixture.WriteCompression)
	require.NotContains(t, fixture.WriteCompression, true, "APPEND writes with drive compression off")
	require.Equal(t, original, fixture.Mode)

	// READ leaves the drive's compression controls untouched.
	exe.endAttempt(jobID)
	require.NoError(t, exe.beginAttempt(jobID, func(error) {}))
	fixture.SelectedCompression = nil
	readTarget := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
	readTarget.ExpectedMediaId, readTarget.ExpectedIdentity, readTarget.ExpectedProfile = stored.ID, stored.Identity, stored.Profile
	read, err := openRead(ctx, backend, readTarget)
	require.NoError(t, err)
	source, err := read.Source(mediapkg.ReadRequest{Path: member.Path, Storage: member.Storage, StoredSize: member.StoredSize})
	require.NoError(t, err)
	destination := filepath.Join(t.TempDir(), "restored")
	runTarFixtureStream(t, &tarFixtureItem{SimpleJob: &transfer.SimpleJob{Path: member.Path, Dsts: []string{destination}}, source: source.Content})
	actual, err := os.ReadFile(destination)
	require.NoError(t, err)
	require.Equal(t, data, actual)
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
	require.Empty(t, fixture.SelectedCompression)
	require.Equal(t, original, fixture.Mode)
	require.Equal(t, fixture.Opens, fixture.Closes)
}

func TestTarInvalidAppendNeverAppliesWritePolicy(t *testing.T) {
	// An unterminated tail does not authorize write-mode controls.
	ctx := context.Background()
	exe, backend, fixture, _ := tarFactoryFixture(t)
	fixture.Mode[18], fixture.Mode[46] = 0xc0, 1
	write, err := newTarFixtureWriteSession(openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE)))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	fixture.Records = append(fixture.Records, tapetest.Record{Data: []byte("unterminated tail")})
	_, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	fixture.SelectedCompression = nil
	original, writes := append([]byte(nil), fixture.Mode...), fixture.Writes
	_, err = newTarFixtureWriteSession(openWrite(ctx, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}))
	require.ErrorContains(t, err, "terminating filemark")
	require.Empty(t, fixture.SelectedCompression)
	require.Equal(t, writes, fixture.Writes)
	require.Equal(t, original, fixture.Mode)
	require.Equal(t, fixture.Opens, fixture.Closes)
}
