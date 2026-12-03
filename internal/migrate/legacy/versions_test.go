package legacy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/samuelncui/yatm/internal/library"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func archivedVersionFixture(t testing.TB, count int) *gorm.DB {
	// Use an on-disk Catalog so migration benchmarks include real commit costs.
	t.Helper()
	db := resourcetest.OpenCatalog(t)
	require.NoError(t, db.AutoMigrate(&stagedLibraryFile{}, &stagedLibraryPosition{}, &stagedLibraryVersion{}))

	// Put each File's second physical copy in a later page; it must not create another version.
	files := make([]*stagedLibraryFile, 0, count)
	copies := make([]*stagedLibraryPosition, 0, 2*count)
	for index := 1; index <= count; index++ {
		name := fmt.Sprintf("file-%06d", index)
		hash := sha256.Sum256([]byte(name))
		signature, err := entity.NewFileSignature(hash[:], int64(index))
		require.NoError(t, err)
		files = append(files, &stagedLibraryFile{
			ID: int64(index), Name: name, Kind: entity.FileKind_FILE_KIND_REGULAR,
			Mode: 0o640, MtimeNS: 1234567890123456789, Hash: hash[:], Size: int64(index), Signature: signature,
		})
		for medium := 1; medium <= 2; medium++ {
			copies = append(copies, &stagedLibraryPosition{
				Position: library.Position{
					ID: int64((medium-1)*count + index), MediaID: int64(medium), Path: name, Size: int64(index),
					FileDetail: &entity.PositionFile{Mode: 0o644, MtimeNs: 1234567890000000000},
				},
				FileID: int64(index), Hash: hash[:],
			})
		}
	}
	require.NoError(t, db.CreateInBatches(files, 256).Error)
	require.NoError(t, db.CreateInBatches(copies, 256).Error)
	return db
}

func TestPrepareArchivedVersionsAcrossPages(t *testing.T) {
	// Include matching and older content, plus an unowned physical copy.
	db := archivedVersionFixture(t, 257)
	hash := sha256.Sum256([]byte("older content"))
	require.NoError(t, db.Create([]*stagedLibraryPosition{
		{Position: library.Position{ID: 600, MediaID: 3, Path: "old", Size: 13, FileDetail: &entity.PositionFile{Mode: 0o600, MtimeNs: 123}}, FileID: 1, Hash: hash[:]},
		{Position: library.Position{ID: 601, MediaID: 3, Path: "unowned", Size: 13}, Hash: hash[:]},
	}).Error)
	var before []*stagedLibraryFile
	require.NoError(t, db.Order("id").Find(&before).Error)

	// Matching copies use File metadata; historical content keeps the copy's metadata.
	report := &Report{}
	require.NoError(t, prepareArchivedVersions(context.Background(), db, report))
	require.Empty(t, report.Warnings)
	var versions []*stagedLibraryVersion
	require.NoError(t, db.Order("id").Find(&versions).Error)
	require.Len(t, versions, 258)
	for index, version := range versions[:257] {
		require.Equal(t, before[index].ID, version.FileID)
		require.Equal(t, before[index].Signature, version.Signature)
		require.Equal(t, before[index].Mode, version.Mode)
		require.Equal(t, before[index].MtimeNS, version.MtimeNS)
	}
	require.Equal(t, int64(1), versions[257].FileID)
	require.Equal(t, uint32(0o600), versions[257].Mode)
	require.Equal(t, int64(123), versions[257].MtimeNS)

	// Every physical copy retains its evidence and gets a signature without altering File facts.
	var copies []*stagedLibraryPosition
	require.NoError(t, db.Order("id").Find(&copies).Error)
	require.Len(t, copies, 516)
	for _, copy := range copies {
		signature, err := entity.NewFileSignature(copy.Hash, copy.Size)
		require.NoError(t, err)
		require.Equal(t, signature, copy.Signature)
	}
	var after []*stagedLibraryFile
	require.NoError(t, db.Order("id").Find(&after).Error)
	require.Equal(t, before, after)
}

func BenchmarkPrepareArchivedVersions(b *testing.B) {
	for index := 0; index < b.N; index++ {
		// Each operation consumes fresh staging tables; setup and result checks are not timed.
		b.StopTimer()
		db := archivedVersionFixture(b, 10000)
		report := &Report{}
		b.StartTimer()
		err := prepareArchivedVersions(context.Background(), db, report)
		b.StopTimer()

		// Count saved versions to prevent a faster incomplete migration from passing.
		require.NoError(b, err)
		require.Empty(b, report.Warnings)
		var count int64
		require.NoError(b, db.Model(&stagedLibraryVersion{}).Count(&count).Error)
		require.Equal(b, int64(10000), count)
	}
}
