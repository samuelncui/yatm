package library

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/dataformat"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCatalogReadersAndTransactionViewsUseTheirOwnedConnections(t *testing.T) {
	// Exercise Library and Settings consumers, not only raw SQLite connections.
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(t.TempDir(), "catalog.db"), func(db *gorm.DB) error {
		_, err := dataformat.CheckCatalog(db)
		return err
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	settings := settingspkg.NewWithCatalog(catalog.Write, catalog.Read, settingspkg.PreviewDefinition{})
	lib := NewWithCatalog(catalog.Write, catalog.Read, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	location := &Location{Name: "original", ExecutorID: "local", RootPath: t.TempDir(), Config: &entity.LocationConfig{}}
	require.NoError(t, lib.CreateLocation(ctx, location))
	_, err = settings.Library.Save(ctx, &entity.LibrarySettings{IncludeFilesWithoutVersions: true})
	require.NoError(t, err)

	// The writer sees its own updates while public readers still see committed values.
	tx := catalog.Write.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer func() { _ = tx.Rollback().Error }()
	require.NoError(t, tx.Model(&Location{}).Where("id = ?", location.ID).Update("name", "changed").Error)
	view := lib.transactionView(tx)
	transactionSettings := settings.WithDB(tx)
	_, err = transactionSettings.General.Save(ctx, &entity.GeneralSettings{ConfirmRemove: false})
	require.NoError(t, err)
	_, err = transactionSettings.Library.Save(ctx, &entity.LibrarySettings{IncludeFilesWithoutVersions: false})
	require.NoError(t, err)
	committed, err := lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)
	require.Equal(t, "original", committed.Name)
	current, err := view.GetLocation(ctx, location.ID)
	require.NoError(t, err)
	require.Equal(t, "changed", current.Name)
	committedSettings, err := settings.General.Current(ctx)
	require.NoError(t, err)
	require.True(t, committedSettings.ConfirmRemove)
	currentSettings, err := transactionSettings.General.Current(ctx)
	require.NoError(t, err)
	require.False(t, currentSettings.ConfirmRemove)

	// The Library's own group reads follow the same split.
	committedScope, err := lib.ResolveFileScope(ctx, entity.FileScope_FILE_SCOPE_DEFAULT)
	require.NoError(t, err)
	require.Equal(t, entity.FileScope_FILE_SCOPE_ALL, committedScope)
	currentScope, err := view.ResolveFileScope(ctx, entity.FileScope_FILE_SCOPE_DEFAULT)
	require.NoError(t, err)
	require.Equal(t, entity.FileScope_FILE_SCOPE_SAVED, currentScope)

	// The same long-lived readers see the next committed transaction normally.
	require.NoError(t, tx.Commit().Error)
	committed, err = lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)
	require.Equal(t, "changed", committed.Name)
	committedSettings, err = settings.General.Current(ctx)
	require.NoError(t, err)
	require.False(t, committedSettings.ConfirmRemove)
}
