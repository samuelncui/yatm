package apis_test

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMediaRenameChangesOnlyTheLibraryName(t *testing.T) {
	ctx := context.Background()
	fixture := newContentFixture(t)
	stored, err := fixture.lib.CreateMedia(ctx, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "9d2f6a31-5c84-4e17-b0a9-3e7c1f58d240",
		Name: "9d2f6a31-5c84-4e17-b0a9-3e7c1f58d240", Profile: entity.NewVolumeProfile("", false),
	})
	require.NoError(t, err)
	client := entity.NewMediaServiceClient(domainConnection(t, fixture.api))

	reply, err := client.Rename(ctx, &entity.RenameMediaRequest{Id: stored.ID, Name: " HSH721414ALN6M0 SN0A1B2C "})
	require.NoError(t, err)
	require.Equal(t, "HSH721414ALN6M0 SN0A1B2C", reply.Media.Name)
	require.Equal(t, stored.Identity, reply.Media.Identity)

	listed, err := client.List(ctx, (&entity.MediaIds{Ids: []int64{stored.ID}}).Pack())
	require.NoError(t, err)
	require.Len(t, listed.Media, 1)
	require.Equal(t, "HSH721414ALN6M0 SN0A1B2C", listed.Media[0].Name)

	for _, req := range []*entity.RenameMediaRequest{{Id: stored.ID, Name: "  "}, {Id: stored.ID, Name: "a/b"}, {Name: "x"}} {
		_, err = client.Rename(ctx, req)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "request=%v", req)
	}
	_, err = client.Rename(ctx, &entity.RenameMediaRequest{Id: stored.ID + 100, Name: "x"})
	require.Equal(t, codes.NotFound, status.Code(err))
}
