package library

import (
	"context"
	"errors"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRelocateOriginalMovesTheOriginalAsOneFact(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := &Location{Name: "Originals", ExecutorID: "local", RootPath: t.TempDir()}
	require.NoError(t, lib.CreateLocation(ctx, location))
	moved := &File{Name: "moved", Kind: entity.FileKind_FILE_KIND_REGULAR}
	other := &File{Name: "other", Kind: entity.FileKind_FILE_KIND_REGULAR}
	directory := &File{Name: "directory", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	createFileRows(t, db, moved, other, directory)
	require.NoError(t, db.Create(&FileLocation{FileID: moved.ID, LocationID: location.ID, Path: "before.txt", Mode: 0o644}).Error)
	require.NoError(t, db.Create(&FileTrackingKey{FileID: moved.ID, Kind: TrackingNative, Scope: "s", KeyValue: []byte("before")}).Error)
	require.NoError(t, db.Create(&FileLocation{FileID: other.ID, LocationID: location.ID, Path: "occupied.txt", Mode: 0o644}).Error)
	observed := func(path string) *ObservedEntry { return &ObservedEntry{Path: path, Size: 1, Mode: 0o644, MtimeNS: 1} }
	original := func() (string, int64) {
		var stored FileLocation
		require.NoError(t, db.Where("file_id = ?", moved.ID).Limit(1).Find(&stored).Error)
		var keys int64
		require.NoError(t, db.Model(&FileTrackingKey{}).Where("file_id = ?", moved.ID).Count(&keys).Error)
		return stored.Path, keys
	}

	// A dry run refuses what the real call refuses and changes nothing.
	for _, dryRun := range []bool{true, false} {
		err := lib.RelocateOriginal(ctx, moved.ID, location.ID, observed("occupied.txt"), dryRun)
		require.ErrorIs(t, err, ErrLocationConflict)
		require.ErrorContains(t, lib.RelocateOriginal(ctx, directory.ID, location.ID, observed("free.txt"), dryRun), "only ordinary Files")
	}
	require.NoError(t, lib.RelocateOriginal(ctx, moved.ID, location.ID, observed("chosen.txt"), true))
	path, keys := original()
	require.Equal(t, []any{"before.txt", int64(1)}, []any{path, keys})

	// A failure while admitting the new path keeps the old original and its tracking evidence.
	callback := "test:fail-relocated-original"
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "file_locations" {
			tx.AddError(errors.New("injected admission failure"))
		}
	}))
	require.ErrorContains(t, lib.RelocateOriginal(ctx, moved.ID, location.ID, observed("chosen.txt"), false), "injected admission failure")
	require.NoError(t, db.Callback().Create().Remove(callback))
	path, keys = original()
	require.Equal(t, []any{"before.txt", int64(1)}, []any{path, keys})

	// The real call replaces both.
	require.NoError(t, lib.RelocateOriginal(ctx, moved.ID, location.ID, observed("chosen.txt"), false))
	path, keys = original()
	require.Equal(t, []any{"chosen.txt", int64(0)}, []any{path, keys})
}
