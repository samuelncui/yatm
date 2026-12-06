package apis_test

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pendingPositions adds a changed, a vanished and a healthy copy and leaves the first two pending.
func (fixture *contentFixture) pendingPositions(t *testing.T) map[string]int64 {
	t.Helper()
	for _, name := range []string{"changed.txt", "healthy.txt", "vanished.txt"} {
		fixture.addPosition(t, name, []byte(name))
	}
	positions, _, err := fixture.lib.ListPositionsPage(context.Background(), fixture.media.ID, "", "", 10)
	require.NoError(t, err)
	ids := map[string]int64{}
	for _, position := range positions {
		ids[position.Path] = position.ID
	}
	changed, vanished := ids["changed.txt"], ids["vanished.txt"]

	hash := sha256.Sum256([]byte("new"))
	signature, _ := entity.NewFileSignature(hash[:], 3)
	observed := &entity.PositionObservation{Signature: signature, SizeBytes: 3, Mode: 0o644, MtimeNs: 1}
	_, err = fixture.lib.ApplyScan(context.Background(), fixture.media.ID, 1, func(_ context.Context, additions bool, yield func(*library.ScanApplication) error) error {
		if additions {
			return nil
		}
		if err := yield(&library.ScanApplication{Action: library.ScanCheck, PositionID: changed, Health: entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED,
			Detail: &entity.PositionHealthDetail{CheckedAtNs: 7, JobId: 1, Observed: observed}}); err != nil {
			return err
		}
		return yield(&library.ScanApplication{Action: library.ScanCheck, PositionID: vanished, Health: entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED,
			Detail: &entity.PositionHealthDetail{CheckedAtNs: 7, JobId: 1}})
	})
	require.NoError(t, err)
	return ids
}

func TestMediaListPositionsFiltersByHealth(t *testing.T) {
	ctx := context.Background()
	fixture := newContentFixture(t)
	fixture.pendingPositions(t)
	client := entity.NewMediaServiceClient(domainConnection(t, fixture.api))
	pending := []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED}

	// Pending health passes through unchanged, and the filtered list pages by path.
	limit := int64(1)
	first, err := client.ListPositions(ctx, &entity.ListMediaPositionsRequest{Id: fixture.media.ID, Health: pending, Limit: &limit})
	require.NoError(t, err)
	require.True(t, first.HasMore)
	require.Len(t, first.Positions, 1)
	require.Equal(t, "changed.txt", first.Positions[0].Path)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, first.Positions[0].Health)
	require.Equal(t, int64(7), first.Positions[0].CheckedAtNs)
	after := first.Positions[0].Path
	second, err := client.ListPositions(ctx, &entity.ListMediaPositionsRequest{Id: fixture.media.ID, Health: pending, Limit: &limit, AfterPath: &after})
	require.NoError(t, err)
	require.False(t, second.HasMore)
	require.Len(t, second.Positions, 1)
	require.Equal(t, "vanished.txt", second.Positions[0].Path)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED, second.Positions[0].Health)

	// A health filter lists the whole Media, so a directory is invalid.
	_, err = client.ListPositions(ctx, &entity.ListMediaPositionsRequest{Id: fixture.media.ID, Health: pending, Directory: "dir/"})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestMediaResolveDifferencesValidatesAndResolves(t *testing.T) {
	ctx := context.Background()
	fixture := newContentFixture(t)
	fixture.pendingPositions(t)
	client := entity.NewMediaServiceClient(domainConnection(t, fixture.api))

	for _, req := range []*entity.ResolveDifferencesRequest{
		{},
		{Id: fixture.media.ID},
		{Id: fixture.media.ID, Changed: entity.ScanContentChoice(99)},
		{Id: fixture.media.ID, Vanished: entity.ScanVanishedChoice(99)},
		{Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT},
	} {
		_, err := client.ResolveDifferences(ctx, req)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "request=%v", req)
	}
	_, err := client.ResolveDifferences(ctx, nil)
	require.Error(t, err)
	_, err = client.ResolveDifferences(ctx, &entity.ResolveDifferencesRequest{Id: fixture.media.ID + 100, Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE})
	require.Equal(t, codes.NotFound, status.Code(err))

	// A valid call resolves the kinds it chose and reports how many copies that was.
	reply, err := client.ResolveDifferences(ctx, &entity.ResolveDifferencesRequest{
		Id: fixture.media.ID, Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT,
		Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING,
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), reply.PositionCount)
	positions, _, err := fixture.lib.ListPositionsPage(ctx, fixture.media.ID, "", "", 10)
	require.NoError(t, err)
	health := map[string]entity.PositionHealth{}
	for _, position := range positions {
		health[position.Path] = position.HealthStatus
	}
	require.Equal(t, map[string]entity.PositionHealth{
		"changed.txt": entity.PositionHealth_POSITION_HEALTH_HEALTHY, "healthy.txt": entity.PositionHealth_POSITION_HEALTH_HEALTHY,
		"vanished.txt": entity.PositionHealth_POSITION_HEALTH_MISSING,
	}, health)
}
