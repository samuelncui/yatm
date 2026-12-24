package restore

import (
	"context"
	"crypto/sha256"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRestoreFreezesTarLocatorThroughReopenedBundle(t *testing.T) {
	// Publish a tar Position with physical placement independent of FileVersion facts.
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	metadata := (&entity.TarMetadata{TapeFile: 3, OffsetBytes: 512}).Pack()
	media := &library.Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "TAR001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 262144), "")}
	hash := sha256.Sum256([]byte("saved"))
	stored, err := lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: "archives/0000000000000003/file.txt", Mode: 0644, Size: 5, Hash: hash[:], StorageMetadata: metadata, StoredSize: proto.Int64(2062)})
	})
	require.NoError(t, err)
	positions, err := lib.ListMediaFilePositions(ctx, stored.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	_, err = lib.ImportArchivePositions(ctx, []int64{positions[0].ID})
	require.NoError(t, err)
	file, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/TAR001/archives/0000000000000003/file.txt")
	require.NoError(t, err)
	job := createRestoreJob(t, exe, file.ID)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	var copy Copy
	require.NoError(t, runner.db.First(&copy).Error)
	require.True(t, proto.Equal(metadata, copy.PlacementDetail.GetStorageMetadata()))
	var frozen File
	require.NoError(t, runner.db.First(&frozen, copy.ItemID).Error)
	candidate := newCopyCandidate(&copy, &frozen)
	copy.PlacementDetail.GetStorageMetadata().GetTar().TapeFile = 99
	request := candidate.readRequest()
	require.EqualValues(t, 3, request.Storage.Metadata.GetTar().TapeFile)
	require.Equal(t, proto.Int64(2062), request.StoredSize, "a tar read needs the copy's stored size")

	// Closing and reopening the runner reads the same nullable BLOB without a Catalog lookup.
	require.NoError(t, value.Close())
	reopened, err := newRunner(ctx, exe, job)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	var persisted Copy
	require.NoError(t, reopened.(*jobRestoreRunner).db.First(&persisted).Error)
	require.True(t, proto.Equal(metadata, persisted.PlacementDetail.GetStorageMetadata()))
	require.EqualValues(t, 2062, persisted.PlacementDetail.GetStoredSize())
}
