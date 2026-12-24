package library

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

func TestDeleteReportsRunBesideAWriteTransaction(t *testing.T) {
	// Dry-run reports read the reader pool, so a held write transaction does not delay them.
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(t.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(t, lib.AutoMigrate())
	media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "report-beside")
	recordParityCopies(t, catalog.Write, media, parityCopy{"a.txt", "A"})
	location := &Location{Name: "Reported", ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "source")}
	require.NoError(t, lib.CreateLocation(context.Background(), location))
	createFileRows(t, catalog.Write, &File{Name: "orphan.txt", Kind: entity.FileKind_FILE_KIND_REGULAR})
	require.NoError(t, catalog.Write.Create(&Position{MediaID: media.ID + 100, Path: "orphan"}).Error)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx := catalog.Write.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer func() { _ = tx.Rollback().Error }()
	require.NoError(t, tx.Create(&fileRow{Name: "pending", Kind: entity.FileKind_FILE_KIND_DIRECTORY}).Error)

	trim, err := lib.Trim(ctx, true, true, true)
	require.NoError(t, err)
	require.Equal(t, TrimResult{Positions: 1, Files: 1}, *trim)
	deleted, err := lib.DeleteMedia(ctx, true, media.ID, media.ID+1)
	require.NoError(t, err)
	require.Equal(t, MediaDeleteResult{Media: 1, Positions: 1}, *deleted)
	removed, err := lib.DeleteLocation(ctx, location.ID, true)
	require.NoError(t, err)
	require.Equal(t, LocationDeleteResult{Locations: 1}, *removed)
}

func TestBatchedTrimMatchesItsDryRun(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const orphans = 2*deleteBatch + 7
	for i := 0; i < orphans; i++ {
		require.NoError(t, db.Create(&Position{MediaID: 9999, Path: "p" + strconv.Itoa(i)}).Error)
	}
	files := make([]*fileRow, 0, 2*deleteBatch+3)
	for i := 0; i < 2*deleteBatch+3; i++ {
		files = append(files, &fileRow{Name: "orphan" + strconv.Itoa(i), Kind: entity.FileKind_FILE_KIND_REGULAR})
	}
	require.NoError(t, db.CreateInBatches(files, batchSize).Error)
	preview, err := lib.Trim(ctx, true, true, true)
	require.NoError(t, err)
	require.Equal(t, TrimResult{Positions: orphans, Files: 2*deleteBatch + 3}, *preview)
	applied, err := lib.Trim(ctx, true, true, false)
	require.NoError(t, err)
	require.Equal(t, *preview, *applied)
	again, err := lib.Trim(ctx, true, true, false)
	require.NoError(t, err)
	require.Equal(t, TrimResult{}, *again)
}

func TestTrimKeepsAFileSavedAfterItsSelection(t *testing.T) {
	// An Archive can publish its raw input between Trim's selection and its write; the File stays
	// with its new version.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	saved := &File{Name: "saved", Kind: entity.FileKind_FILE_KIND_REGULAR}
	createFileRows(t, db, saved, &File{Name: "orphan", Kind: entity.FileKind_FILE_KIND_REGULAR})
	callback, selected := "test:save-after-trim-selection", false
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "files" && !selected {
			selected = true
			require.NoError(t, db.Session(&gorm.Session{NewDB: true}).Create(&FileVersion{FileID: saved.ID, Signature: []byte("saved")}).Error)
		}
	}))
	trim, err := lib.Trim(ctx, false, true, false)
	require.NoError(t, err)
	require.NoError(t, db.Callback().Query().Remove(callback))
	require.True(t, selected)
	require.Equal(t, TrimResult{Files: 1}, *trim)
	var names []string
	require.NoError(t, db.Model(ModelFile).Pluck("name", &names).Error)
	require.Equal(t, []string{"saved"}, names)
}

func TestTrimAndAnArchiveLeaveNoVersionWithoutItsFile(t *testing.T) {
	// An Archive publishes raw inputs while Trim removes Files without a version. Either the Archive is first
	// and the Files stay, or Trim is and the publication fails.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	for round := range 5 {
		inputs := make([]*fileRow, 500)
		for index := range inputs {
			inputs[index] = &fileRow{Name: fmt.Sprintf("%d-%03d", round, index), Kind: entity.FileKind_FILE_KIND_REGULAR}
		}
		require.NoError(t, db.CreateInBatches(inputs, batchSize).Error)
		files := make([]*MediaFile, len(inputs))
		for index, input := range inputs {
			hash := sha256.Sum256([]byte(input.Name))
			files[index] = &MediaFile{Expected: &entity.ExpectedFile{FileId: input.ID}, Path: input.Name, Size: 1, Mode: 0o644, Hash: hash[:], WriteTime: time.Unix(1, 0)}
		}

		var group errgroup.Group
		var published error
		group.Go(func() error {
			_, published = lib.CommitMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: fmt.Sprintf("00000000-0000-0000-0000-%012d", round+1),
				Profile: entity.NewVolumeProfile("", false)}, mediaFileSource(files...))
			return nil
		})
		group.Go(func() error { _, err := lib.Trim(ctx, false, true, false); return err })
		require.NoError(t, group.Wait())
		if published != nil {
			require.ErrorContains(t, published, "selected Archive File is missing")
		}
		var orphans int64
		require.NoError(t, db.Model(&FileVersion{}).Where("NOT EXISTS (SELECT 1 FROM files WHERE files.id = file_versions.file_id)").Count(&orphans).Error)
		require.Zero(t, orphans, "round %d", round)
	}
}

func TestDeleteLocationRemovesEachBatchAsOneWrite(t *testing.T) {
	// A failure in the second batch keeps the first batch removed and the second whole, its originals
	// with their tracking keys; deleting again removes the rest and keeps the other Location.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := &Location{Name: "Gone", ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "gone")}
	other := &Location{Name: "Kept", ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "kept")}
	require.NoError(t, lib.CreateLocation(ctx, location))
	require.NoError(t, lib.CreateLocation(ctx, other))
	const count = deleteBatch + 5
	files := make([]*fileRow, 0, count+1)
	for i := 0; i <= count; i++ {
		files = append(files, &fileRow{Name: "f" + strconv.Itoa(i), Kind: entity.FileKind_FILE_KIND_REGULAR})
	}
	require.NoError(t, db.CreateInBatches(files, batchSize).Error)
	originals := make([]*FileLocation, 0, len(files))
	keys := make([]*FileTrackingKey, 0, len(files))
	for i, file := range files {
		owner := location.ID
		if i == count {
			owner = other.ID
		}
		originals = append(originals, &FileLocation{FileID: file.ID, LocationID: owner, Path: file.Name})
		keys = append(keys, &FileTrackingKey{FileID: file.ID, Kind: TrackingNative, Scope: "s", KeyValue: []byte(file.Name)})
	}
	require.NoError(t, db.CreateInBatches(originals, batchSize).Error)
	require.NoError(t, db.CreateInBatches(keys, batchSize).Error)
	rows := func() [2]int64 {
		var result [2]int64
		require.NoError(t, db.Model(&FileLocation{}).Count(&result[0]).Error)
		require.NoError(t, db.Model(&FileTrackingKey{}).Count(&result[1]).Error)
		return result
	}

	callback, deletes := "test:delete-location-interrupted", 0
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "file_locations" {
			if deletes++; deletes == 2 {
				tx.AddError(errors.New("injected deletion interruption"))
			}
		}
	}))
	_, err := lib.DeleteLocation(ctx, location.ID, false)
	require.ErrorContains(t, err, "injected deletion interruption")
	require.NoError(t, db.Callback().Delete().Remove(callback))
	require.Equal(t, [2]int64{count + 1 - deleteBatch, count + 1 - deleteBatch}, rows())

	removed, err := lib.DeleteLocation(ctx, location.ID, false)
	require.NoError(t, err)
	require.Equal(t, LocationDeleteResult{Locations: 1, Originals: count - deleteBatch}, *removed)
	require.Equal(t, [2]int64{1, 1}, rows())
}

func TestRealDeletesReportAffectedRows(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "real-delete")
	recordParityCopies(t, db, media, parityCopy{"d/a.txt", "A"})
	var positions int64
	require.NoError(t, db.Model(ModelPosition).Where("media_id = ?", media.ID).Count(&positions).Error)
	result, err := lib.DeleteMedia(ctx, false, media.ID, media.ID, media.ID+50)
	require.NoError(t, err)
	require.Equal(t, MediaDeleteResult{Media: 1, Positions: positions}, *result)
	empty, err := lib.DeleteMedia(ctx, false, media.ID)
	require.NoError(t, err)
	require.Equal(t, MediaDeleteResult{}, *empty)

	location := &Location{Name: "Gone", ExecutorID: "local", RootPath: filepath.Join(t.TempDir(), "source")}
	require.NoError(t, lib.CreateLocation(ctx, location))
	gone, err := lib.DeleteLocation(ctx, location.ID, false)
	require.NoError(t, err)
	require.Equal(t, LocationDeleteResult{Locations: 1}, *gone)
	_, err = lib.DeleteLocation(ctx, location.ID, false)
	require.Error(t, err)
}
