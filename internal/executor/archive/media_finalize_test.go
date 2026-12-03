package archive

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestResetUnverifiedItemsKeepsEveryCapturedSuccess(t *testing.T) {
	// Record independent successful Index entries around one unverified candidate.
	db := newReconciliationItemDB(t)
	for index, path := range []string{"a.txt", "b.txt", "c.txt"} {
		require.NoError(t, db.Create(&Item{
			ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: 1,
			TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
			Result: &entity.ArchiveCopyResult{SizeBytes: 1, Signature: testSignature(make([]byte, 32), 1)},
		}).Error)
	}
	require.NoError(t, attachCompletedStorage(db, reconciliationIndexEntry("a.txt", 1)))
	require.NoError(t, attachCompletedStorage(db, reconciliationIndexEntry("c.txt", 1)))

	// Each file is verified on its own against the final Index, whether or not the Tape is full.
	reset, err := resetUnverifiedItems(db)
	require.NoError(t, err)
	require.Equal(t, int64(1), reset)
	var items []*Item
	require.NoError(t, db.Order("target_path").Find(&items).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, items[0].Status)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, items[1].Status)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, items[2].Status)
}

func newReconciliationItemDB(t *testing.T) *gorm.DB {
	t.Helper()

	// Reconciliation owns Archive's current durable manifest rows.
	db, err := resource.OpenSQLite(":memory:")
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Item{}))
	return db.WithContext(context.Background())
}

func reconciliationIndexEntry(path string, size int64) *mediapkg.CompletedFile {
	return &mediapkg.CompletedFile{
		Path: path, Size: size,
		Storage: &entity.StoragePosition{
			Order: []byte{1}, Metadata: (&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{Partition: "b"}}}).Pack(),
		},
	}
}

func TestFullTapeKeepsEachVerifiedFileWhateverItsPosition(t *testing.T) {
	// The final Index confirms the first and last file but not the middle one, which a full Tape
	// stopped; the two confirmed files stay staged and only the middle one returns to PENDING.
	items := make([]*Item, 0, 3)
	for index, path := range []string{"a.txt", "b.txt", "c.txt"} {
		items = append(items, &Item{
			ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: 1,
			TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
			Result: &entity.ArchiveCopyResult{SizeBytes: 1, Signature: testSignature(make([]byte, 32), 1)},
		})
	}
	runner := newItemTestRunner(t, items...)
	inventory := func(_ context.Context, yield func(*mediapkg.CompletedFile) error) error {
		for _, path := range []string{"a.txt", "c.txt"} {
			if err := yield(reconciliationIndexEntry(path, 1)); err != nil {
				return err
			}
		}
		return nil
	}
	err := runner.reconcileWriteResult(context.Background(), &mediapkg.WriteResult{
		Media: &mediapkg.Descriptor{}, Inventory: inventory, Stop: mediapkg.ErrTargetNoSpace,
	})
	require.NoError(t, err)
	for id, want := range map[int64]entity.CopyStatus{
		1: entity.CopyStatus_COPY_STATUS_STAGED, 2: entity.CopyStatus_COPY_STATUS_PENDING, 3: entity.CopyStatus_COPY_STATUS_STAGED,
	} {
		require.Equal(t, want, runnerItem(t, runner, id).Status)
	}
}
