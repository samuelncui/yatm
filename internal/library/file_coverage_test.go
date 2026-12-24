package library

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOriginalPublicationRetainsExistingCoverageAsOwnVersion(t *testing.T) {
	// Archive another independently organized File with an opaque signature and known dates.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	archived := &File{Name: "archive-name", Note: "other annotations"}
	require.NoError(t, lib.SaveFile(ctx, archived))
	signature := []byte{0, 255, 4, 80}
	observation := observedTestEntry("handbook.md", "saved content")
	observation.Signature, observation.Mode = signature, 0600
	first, last := int64(100), int64(200)
	require.NoError(t, db.Create(&FileVersion{FileID: archived.ID, Signature: signature,
		Size: observation.Size, Mode: 0644, MtimeNS: 9,
		FirstArchivedAtNS: &first, LastArchivedAtNS: &last}).Error)
	copy := &Position{MediaID: 1, Path: "other-name", Signature: signature, Size: observation.Size}
	require.NoError(t, lib.db.Create(copy).Error)
	location := locationTestSource(t, lib)

	// Original publication creates one saved version, using this original's metadata without copying annotations.
	location, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(observation), nil, nil)
	require.NoError(t, err)
	versions, more, err := lib.ListFileVersions(ctx, observation.FileID, 0, 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, versions, 1)
	saved := versions[0]
	require.NotEqual(t, archived.ID, saved.FileID)
	require.Equal(t, signature, saved.Signature)
	require.Equal(t, observation.Mode, saved.Mode)
	require.Equal(t, observation.MtimeNS, saved.MtimeNS)
	require.Equal(t, &first, saved.FirstArchivedAtNS)
	require.Equal(t, &last, saved.LastArchivedAtNS)
	file, err := lib.GetFile(ctx, observation.FileID)
	require.NoError(t, err)
	require.Empty(t, file.Note)

	// Additional physical copies and repeated original publication never duplicate versions or invent later dates.
	require.NoError(t, lib.db.Create(&Position{MediaID: 2, Path: "second", Signature: signature,
		Size: observation.Size, WrittenAtNS: time.Now().UnixNano()}).Error)
	location, err = lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(observation), nil, nil)
	require.NoError(t, err)
	versions, _, err = lib.ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []*FileVersion{saved}, versions)
	copies, more, err := lib.ListContentCopies(ctx, signature, 0, 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, copies, 2)

	// Editing and later unlinking the original retain the saved state and its restore metadata.
	changed := observedTestEntry("handbook.md", "new unsaved content")
	changed.FileID = file.ID
	location, err = lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(changed), nil, nil)
	require.NoError(t, err)
	_, err = lib.DeleteLocation(ctx, location.ID, false)
	require.NoError(t, err)
	require.NoError(t, lib.db.Delete(&Position{}, copy.ID).Error)
	versions, _, err = lib.ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []*FileVersion{saved}, versions)
}

func TestInventoryPublicationRetainsAlreadyIndexedContent(t *testing.T) {
	for _, operation := range []string{"archive", "scan"} {
		t.Run(operation, func(t *testing.T) {
			// Two independent originals exist before any physical archive copy.
			ctx := context.Background()
			_, lib := newTestLibrary(t)
			location := locationTestSource(t, lib)
			one, two := observedTestEntry("one", "same"), observedTestEntry("two", "same")
			_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(one, two), nil, nil)
			require.NoError(t, err)
			media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
				Identity: "11111111-1111-1111-1111-111111111111", Name: "Archive",
				Profile: entity.NewVolumeProfile("", false)})
			require.NoError(t, err)

			// Each public inventory publication boundary establishes both Files' saved versions.
			switch operation {
			case "archive":
				_, err = lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*MediaFile) error) error {
					return yield(&MediaFile{Path: "saved", Size: one.Size, Hash: contentHash(one.Signature), Mode: 0644,
						Expected: &entity.ExpectedFile{FileId: one.FileID, Signature: one.Signature,
							SizeBytes: one.Size, Mode: one.Mode, MtimeNs: one.MtimeNS}})
				})
			case "scan":
				_, err = lib.ApplyScan(ctx, media.ID, 1, scanApplications(&ScanApplication{Action: ScanAdd, Entry: &entity.ScanEntry{
					Path: "saved", Signature: one.Signature, SizeBytes: one.Size, Mode: 0644, MtimeNs: 123}}))
			}
			require.NoError(t, err)

			// Copies are shared but File identity, restore facts and historical dates are not fabricated.
			for _, observation := range []*ObservedEntry{one, two} {
				versions, _, err := lib.ListFileVersions(ctx, observation.FileID, 0, 10)
				require.NoError(t, err)
				require.Len(t, versions, 1)
				require.Equal(t, observation.Signature, versions[0].Signature)
				require.Equal(t, observation.MtimeNS, versions[0].MtimeNS)
				if operation == "archive" {
					require.NotNil(t, versions[0].FirstArchivedAtNS)
					continue
				}
				require.Nil(t, versions[0].FirstArchivedAtNS)
				require.Nil(t, versions[0].LastArchivedAtNS)
			}
		})
	}
}

func TestCoveredVersionsImportReconcilesCatalog(t *testing.T) {
	// Import derives covered versions from complete original and inventory groups.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	one := observedTestEntry("one", "same")
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(one), nil, nil)
	require.NoError(t, err)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "11111111-1111-1111-1111-111111111111",
		Profile:  entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "copy", Signature: one.Signature, Size: one.Size}).Error)

	var backup bytes.Buffer
	require.NoError(t, lib.Export(ctx, &backup, []entity.LibraryEntityType{
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION,
	}))
	// Import handles complete entity groups before deriving versions, regardless of root confirmation.
	_, imported := newTestLibrary(t)
	require.NoError(t, imported.Import(ctx, bytes.NewReader(backup.Bytes()), false))
	versions, _, err := imported.ListFileVersions(ctx, one.FileID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	if _, err := imported.GetLocation(ctx, location.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCoveredVersionsBoundedPublication(t *testing.T) {
	// Every page of originals publishes its covered versions once, without merging equal content.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	signature := []byte{255, 0, 3}
	require.NoError(t, lib.db.Create(&Position{MediaID: 1, Path: "saved", Signature: signature, Size: 9}).Error)
	rows := make([]*ObservedEntry, batchSize+3)
	for index := range rows {
		rows[index] = &ObservedEntry{Path: fmt.Sprintf("%04d", index), Signature: signature, Size: 9, Mode: 0600}
	}
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(rows...), nil, nil)
	require.NoError(t, err)
	var count int64
	require.NoError(t, db.Model(&FileVersion{}).Count(&count).Error)
	require.EqualValues(t, len(rows), count)
}

func TestCoveredVersionsNewMediaCoversEveryOriginalOnce(t *testing.T) {
	// Publish more unsaved originals than one batch, each with its own content and mtime.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	rows := make([]*ObservedEntry, batchSize*2+3)
	for index := range rows {
		rows[index] = observedTestEntry(fmt.Sprintf("%04d", index), fmt.Sprintf("content %d", index))
		rows[index].MtimeNS = int64(index + 1)
	}
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(rows...), nil, nil)
	require.NoError(t, err)
	saved := rows[0]
	require.NoError(t, db.Create(&FileVersion{FileID: saved.FileID, Signature: saved.Signature, Size: saved.Size, Mode: 0o600, MtimeNS: 7}).Error)

	// A new Media holds two copies of every content in nested directories.
	_, err = lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "11111111-1111-1111-1111-111111111111",
		Profile: entity.NewVolumeProfile("", false)}, func(_ context.Context, yield func(*MediaFile) error) error {
		for _, copy := range []string{"a", "b"} {
			for index, row := range rows {
				if err := yield(&MediaFile{Path: fmt.Sprintf("%s/%02d/%04d", copy, index/50, index), Size: row.Size,
					Hash: contentHash(row.Signature), Mode: 0o644}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	require.NoError(t, err)

	// Every unsaved original gains one undated version with its own facts; the saved one keeps its version.
	var count int64
	require.NoError(t, db.Model(&FileVersion{}).Count(&count).Error)
	require.EqualValues(t, len(rows), count)
	for index, row := range rows {
		versions, _, err := lib.ListFileVersions(ctx, row.FileID, 0, 10)
		require.NoError(t, err)
		require.Len(t, versions, 1)
		require.Equal(t, row.Signature, versions[0].Signature)
		if index == 0 {
			require.EqualValues(t, 7, versions[0].MtimeNS)
			continue
		}
		require.Equal(t, row.MtimeNS, versions[0].MtimeNS)
		require.Nil(t, versions[0].FirstArchivedAtNS)
	}
}

func TestCoveredVersionsRequireKnownConsistentContent(t *testing.T) {
	for _, scenario := range []string{"unsigned", "directory"} {
		t.Run(scenario, func(t *testing.T) {
			// Only a non-directory copy of known content can establish a version.
			ctx := context.Background()
			db, lib := newTestLibrary(t)
			location := locationTestSource(t, lib)
			original := observedTestEntry("original", "content")
			original.Signature = []byte{0, 255, 100}
			copy := &Position{MediaID: 1, Path: "copy", Signature: original.Signature, Size: original.Size}
			switch scenario {
			case "unsigned":
				original.Signature = nil
			case "directory":
				copy.IsDir = true
			}
			require.NoError(t, lib.db.Create(copy).Error)

			// Invalid or absent evidence cannot create even a transient saved-version record.
			_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(original), nil, nil)
			require.NoError(t, err)
			var count int64
			require.NoError(t, db.Model(&FileVersion{}).Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestCoveredVersionReadsAllCopyPages(t *testing.T) {
	// A known opaque signature may have many physical copies but only one version per File.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observation := observedTestEntry("original", "content")
	observation.Signature = []byte{0, 255, 7}
	for index := 0; index < batchSize+1; index++ {
		copy := &Position{MediaID: 1, Path: fmt.Sprintf("copy-%04d", index), Signature: observation.Signature, Size: observation.Size}
		require.NoError(t, db.Create(copy).Error)
	}

	// Every page of copies is covered without rereading physical files or mutating the observation.
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(observation), nil, nil)
	require.NoError(t, err)
	versions, _, err := lib.ListFileVersions(ctx, observation.FileID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	original, err := readOriginal(ctx, lib, observation.FileID)
	require.NoError(t, err)
	require.Empty(t, contentHash(original.Signature))
}

func TestCoveredVersionsTakeDatesOfTheSameContentOnly(t *testing.T) {
	// Two Files saved this signature, one of them with another size, which contradicts the original.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	observation := observedTestEntry("original", "content")
	for index, saved := range []struct{ size, first, last int64 }{{observation.Size, 300, 400}, {observation.Size + 1, 100, 900}} {
		file := &File{Name: fmt.Sprintf("saved-%d", index)}
		require.NoError(t, lib.SaveFile(ctx, file))
		require.NoError(t, db.Create(&FileVersion{FileID: file.ID, Signature: observation.Signature, Size: saved.size,
			FirstArchivedAtNS: &saved.first, LastArchivedAtNS: &saved.last}).Error)
	}
	require.NoError(t, db.Create(&Position{MediaID: 1, Path: "copy", Signature: observation.Signature, Size: observation.Size}).Error)

	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(observation), nil, nil)
	require.NoError(t, err)
	versions, _, err := lib.ListFileVersions(ctx, observation.FileID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.EqualValues(t, 300, *versions[0].FirstArchivedAtNS)
	require.EqualValues(t, 400, *versions[0].LastArchivedAtNS)
}

func TestCoveredVersionsNeedNoStatementPerFile(t *testing.T) {
	// A Media can cover every original of a Library, and each statement is a round trip on PostgreSQL.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	rows := make([]*ObservedEntry, batchSize)
	for index := range rows {
		rows[index] = observedTestEntry(fmt.Sprintf("%04d", index), fmt.Sprintf("content %d", index))
	}
	_, err := lib.PublishAnalyzed(ctx, location.ID, observedTestManifest(rows...), nil, nil)
	require.NoError(t, err)
	copies := make([]*Position, len(rows))
	for index, row := range rows {
		copies[index] = &Position{MediaID: 1, Path: row.Path, Signature: row.Signature, Size: row.Size}
	}
	require.NoError(t, db.CreateInBatches(copies, 100).Error)

	statements := 0
	count := func(tx *gorm.DB) {
		// GORM builds a subquery through the same callbacks.
		if !tx.DryRun {
			statements++
		}
	}
	require.NoError(t, db.Callback().Create().After("gorm:create").Register("test:count", count))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:count", count))
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:count", count))
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:count", count))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reconcileCoveredVersions(tx, tx) }))
	require.Equal(t, 3, statements, "the versions of a batch, and its first and last dates")
	var versions int64
	require.NoError(t, db.Model(&FileVersion{}).Count(&versions).Error)
	require.EqualValues(t, len(rows), versions)
}
