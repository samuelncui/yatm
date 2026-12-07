package apis_test

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestMediaListPagesAndReportsVolumeRuntime(t *testing.T) {
	// Pages run newest first by ID and keep every registered Media exactly once.
	ctx := context.Background()
	fixture := newContentFixture(t)
	for index, identity := range []string{"ABC001", "ABC002", "ABC003"} {
		_, err := fixture.lib.CreateMedia(ctx, &library.Media{
			Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: identity, Name: identity,
			Profile:     entity.NewTapeProfile(nil, ""),
			CreatedAtNS: int64(index+1) * 1_000_000_000,
		})
		require.NoError(t, err)
	}

	// Metadata pagination retains every registered Media exactly once.
	limit := int64(2)
	first, err := entity.NewMediaServiceClient(domainConnection(t, fixture.api)).List(ctx, (&entity.MediaFilter{Limit: &limit}).Pack())
	require.NoError(t, err)
	require.Len(t, first.Media, 2)
	require.True(t, first.HasMore)
	before := first.Media[len(first.Media)-1].Id
	second, err := entity.NewMediaServiceClient(domainConnection(t, fixture.api)).List(ctx, (&entity.MediaFilter{Limit: &limit, BeforeId: &before}).Pack())
	require.NoError(t, err)
	require.Len(t, second.Media, 2)
	require.False(t, second.HasMore)
	var ids []int64
	for _, media := range append(first.Media, second.Media...) {
		ids = append(ids, media.Id)
	}
	require.Equal(t, []int64{4, 3, 2, 1}, ids)
}

func TestMediaListRejectsMalformedPageBounds(t *testing.T) {
	// A malformed limit or cursor is the caller's to correct.
	client := entity.NewMediaServiceClient(domainConnection(t, newContentFixture(t).api))
	for name, filter := range map[string]*entity.MediaFilter{
		"zero limit":        {Limit: proto.Int64(0)},
		"oversized limit":   {Limit: proto.Int64(1001)},
		"negative after_id": {AfterId: proto.Int64(-1)},
		"zero before_id":    {BeforeId: proto.Int64(0)},
		"both cursors":      {BeforeId: proto.Int64(3), AfterId: proto.Int64(0)},
	} {
		_, err := client.List(context.Background(), filter.Pack())
		require.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}
}

func TestMediaPositionsUseStablePathPagination(t *testing.T) {
	ctx := context.Background()
	fixture := newContentFixture(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		fixture.addPosition(t, name, []byte(name))
	}

	limit := int64(2)
	first, err := entity.NewMediaServiceClient(domainConnection(t, fixture.api)).ListPositions(ctx, &entity.ListMediaPositionsRequest{
		Id: fixture.media.ID, Limit: &limit,
	})
	require.NoError(t, err)
	require.Len(t, first.Positions, 2)
	require.True(t, first.HasMore)
	require.Equal(t, []string{"a.txt", "b.txt"}, []string{first.Positions[0].Path, first.Positions[1].Path})
	after := first.Positions[1].Path
	second, err := entity.NewMediaServiceClient(domainConnection(t, fixture.api)).ListPositions(ctx, &entity.ListMediaPositionsRequest{
		Id: fixture.media.ID, Limit: &limit, AfterPath: &after,
	})
	require.NoError(t, err)
	require.Len(t, second.Positions, 1)
	require.False(t, second.HasMore)
	require.Equal(t, "c.txt", second.Positions[0].Path)
}

func TestMediaPositionsReportStoredSizeOnlyWhenRecorded(t *testing.T) {
	// Publish one copy that records a stored size beside one stored as is.
	ctx := context.Background()
	fixture := newContentFixture(t)
	media, err := fixture.lib.GetMedia(ctx, fixture.media.ID)
	require.NoError(t, err)
	_, err = fixture.lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		compressed := &library.MediaFile{Path: "compressed.txt", Size: 10, StoredSize: proto.Int64(4), Mode: 0o644,
			StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}}
		if err := yield(compressed); err != nil {
			return err
		}
		return yield(&library.MediaFile{Path: "plain.txt", Size: 6, Mode: 0o644})
	})
	require.NoError(t, err)

	// The listed Positions keep the field's presence across the RPC boundary.
	reply, err := entity.NewMediaServiceClient(domainConnection(t, fixture.api)).ListPositions(ctx, &entity.ListMediaPositionsRequest{
		Id: fixture.media.ID,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"compressed.txt", "plain.txt"}, []string{reply.Positions[0].Path, reply.Positions[1].Path})
	require.Equal(t, proto.Int64(4), reply.Positions[0].StoredSizeBytes)
	require.Nil(t, reply.Positions[1].StoredSizeBytes)
}
