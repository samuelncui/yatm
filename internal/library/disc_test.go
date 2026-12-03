package library

import (
	"bytes"
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func testDiscMedia(t *testing.T, uuid, label string) *Media {
	t.Helper()
	return &Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: uuid, Name: label, Profile: entity.NewDiscProfile(label)}
}

func TestDiscMediaValidation(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)

	// The identity is the filesystem UUID, so one UUID is one Disc whatever its label.
	disc, err := lib.CreateMedia(ctx, testDiscMedia(t, "2019-03-01-12-00-00-00", "PHOTOS"))
	require.NoError(t, err)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, disc.Kind)
	_, err = lib.CreateMedia(ctx, testDiscMedia(t, "2019-03-01-12-00-00-00", "OTHER"))
	require.Error(t, err)

	// Every kind accepts only its own profile arm.
	wrongArm := testDiscMedia(t, "wrong", "ARM")
	wrongArm.Profile = entity.NewVolumeProfile("", false)
	_, err = lib.CreateMedia(ctx, wrongArm)
	require.ErrorContains(t, err, "Disc Media profile is invalid")

	discArm := &entity.MediaProfile{Kind: &entity.MediaProfile_Disc{Disc: &entity.DiscProfile{}}}
	for _, kind := range []entity.MediaKind{entity.MediaKind_MEDIA_KIND_TAPE, entity.MediaKind_MEDIA_KIND_VOLUME} {
		_, err = lib.CreateMedia(ctx, &Media{Kind: kind, Identity: "d2719f91-4f8f-4e55-b06e-6b3392b33197", Profile: discArm})
		require.Error(t, err, kind.String())
	}
}

func TestDiscJSONLRoundTripKeepsPositions(t *testing.T) {
	ctx := context.Background()
	_, source := newTestLibrary(t)
	_, target := newTestLibrary(t)
	disc, err := source.CommitMedia(ctx, testDiscMedia(t, "2019-03-01-12-00-00-00", "PHOTOS"), mediaFileSource(
		&MediaFile{Path: "a/one.txt", Size: 3, Mode: 0o644},
		&MediaFile{Path: "two.txt", Size: 4, Mode: 0o644},
	))
	require.NoError(t, err)

	var backup bytes.Buffer
	require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
	}))
	require.NoError(t, target.Import(ctx, &backup, false))

	restored, err := target.GetMedia(ctx, disc.ID)
	require.NoError(t, err)
	require.Equal(t, disc.Identity, restored.Identity)
	require.True(t, proto.Equal(disc.Profile, restored.Profile))
	var count int64
	require.NoError(t, target.db.Model(&Position{}).Where("media_id = ? AND is_dir = ?", disc.ID, false).Count(&count).Error)
	require.Equal(t, int64(2), count)
}

func TestDiscJSONLImportRejectsDuplicateDisc(t *testing.T) {
	ctx := context.Background()
	_, source := newTestLibrary(t)
	_, target := newTestLibrary(t)
	_, err := source.CreateMedia(ctx, testDiscMedia(t, "2019-03-01-12-00-00-00", "PHOTOS"))
	require.NoError(t, err)
	var backup bytes.Buffer
	require.NoError(t, source.Export(ctx, &backup, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))

	// A second row with the same facts under another ID violates the unique kind and identity.
	lines := bytes.Split(bytes.TrimSpace(backup.Bytes()), []byte("\n"))
	require.Len(t, lines, 3)
	duplicate := bytes.Replace(lines[1], []byte(`"id":1,`), []byte(`"id":2,`), 1)
	require.NotEqual(t, lines[1], duplicate)
	snapshot := bytes.Join([][]byte{lines[0], lines[1], duplicate, lines[2]}, []byte("\n"))
	require.Error(t, target.Import(ctx, bytes.NewReader(snapshot), false))
}
