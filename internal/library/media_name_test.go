package library

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRenameMediaChangesOnlyTheName(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	created, err := lib.CreateMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "9d2f6a31-5c84-4e17-b0a9-3e7c1f58d240",
		Name: "9d2f6a31-5c84-4e17-b0a9-3e7c1f58d240", Profile: entity.NewVolumeProfile("", false),
	})
	require.NoError(t, err)

	renamed, err := lib.RenameMedia(ctx, created.ID, "  HSH721414ALN6M0 SN0A1B2C \n")
	require.NoError(t, err)
	require.Equal(t, "HSH721414ALN6M0 SN0A1B2C", renamed.Name)
	require.Equal(t, created.Identity, renamed.Identity)
	require.Equal(t, created.CreatedAtNS, renamed.CreatedAtNS)

	stored, err := lib.GetMedia(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, "HSH721414ALN6M0 SN0A1B2C", stored.Name)
}

func TestRenameMediaRefusesInvalidNamesAndUnknownIDs(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	created, err := lib.CreateMedia(ctx, &Media{
		Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "LTO001", Name: "Original", Profile: entity.NewTapeProfile(nil, ""),
	})
	require.NoError(t, err)

	for _, name := range []string{"", "  \t", "a/b", strings.Repeat("x", entity.MaxNameBytes+1)} {
		_, err := lib.RenameMedia(ctx, created.ID, name)
		require.ErrorIs(t, err, ErrInvalidMediaName, "name=%q", name)
	}
	stored, err := lib.GetMedia(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, "Original", stored.Name)

	_, err = lib.RenameMedia(ctx, created.ID+100, "Other")
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestCommitMediaAppendsAfterAPendingRename(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)
	hash := sha256.Sum256([]byte("fixture"))
	created, err := lib.CommitMedia(ctx, testTapeMedia("abc001"), mediaFileSource(testLTFSFile("files/first.txt", 5, time.Unix(2, 0), hash[:])))
	require.NoError(t, err)

	// An Archive prepared before the rename still carries the old name in its descriptor.
	stale := *created
	_, err = lib.RenameMedia(ctx, created.ID, "Renamed Tape")
	require.NoError(t, err)
	appended, err := lib.CommitMedia(ctx, &stale, mediaFileSource(testLTFSFile("files/second.txt", 7, time.Unix(3, 0), hash[:])))
	require.NoError(t, err)
	require.Equal(t, "Renamed Tape", appended.Name)
	require.Equal(t, created.WrittenBytes+7, appended.WrittenBytes)
}
