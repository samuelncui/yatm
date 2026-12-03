package apis

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
)

func setupLocationAPI(t *testing.T) (*API, *locationService, string) {
	t.Helper()
	api, service, root, _ := setupLocationCatalog(t)
	return api, service, root
}

// setupLocationCatalog also returns the Catalog DSN for tests that open a second connection.
func setupLocationCatalog(t *testing.T) (*API, *locationService, string, string) {
	// Use an isolated permitted namespace with separate runtime resources.
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	db, dsn := resourcetest.OpenCatalogDSN(t)
	settings := settingspkg.New(db, preview.SettingsDefinition())
	l := library.NewWithSettings(db, settings.LibraryReader)
	work := t.TempDir()
	require.NoError(t, l.PrepareTemporary(work))
	require.NoError(t, l.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	exe := executor.New(db, l, settings, nil, executor.Paths{Access: []executor.AccessRange{{Root: root}}, Work: work}, executor.Scripts{}, nil)
	api := New(l, exe, settings)
	return api, &locationService{api: api}, root, dsn
}

// admitLocationEntry admits one live entry through the executor admission used by explicit metadata updates.
func admitLocationEntry(t *testing.T, api *API, ref *entity.LocationEntryRef) int64 {
	t.Helper()
	admitted, err := api.exe.AdmitLocationEntries(context.Background(), []*entity.LocationEntryRef{ref})
	require.NoError(t, err)
	require.Len(t, admitted, 1)
	return admitted[0].FileID
}

func TestLocationRegistrationBoundariesAndConfiguration(t *testing.T) {
	// Authored rules are preserved; an unconfigured registration starts from the default rules.
	_, service, root := setupLocationAPI(t)
	ctx := context.Background()
	created, err := service.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Whole root", RootPath: root, Config: &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore", Text: "future/"}, UseMmap: true}}})
	require.NoError(t, err)
	require.Equal(t, "future/", created.Location.Config.GetIgnore().GetText())
	require.True(t, created.Location.Config.GetUseMmap())
	defaultedRoot := filepath.Join(root, "defaulted")
	require.NoError(t, os.Mkdir(defaultedRoot, 0755))
	defaulted, err := service.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Default rules", RootPath: defaultedRoot}})
	require.NoError(t, err)
	require.Contains(t, defaulted.Location.Config.GetIgnore().GetText(), ".yatm-fileops-*")
	require.False(t, defaulted.Location.Config.GetUseMmap())
	changed, err := service.Update(ctx, &entity.UpdateLocationRequest{Location: &entity.Location{
		Id: created.Location.Id, Name: "Whole root", RootPath: root,
		Config: &entity.LocationConfig{Ignore: &entity.IgnoreRules{Format: "gitignore", Text: "future/"}},
	}})
	require.NoError(t, err)
	require.False(t, changed.Location.Config.GetUseMmap())
	reloaded, err := service.Get(ctx, &entity.GetLocationRequest{Id: created.Location.Id})
	require.NoError(t, err)
	require.False(t, reloaded.Location.Config.GetUseMmap())
	_, err = service.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Duplicate", RootPath: root}})
	require.Error(t, err)

	// Known symlinks and lexical path escapes are refused at the registration boundary.
	out := t.TempDir()
	require.NoError(t, os.Symlink(out, filepath.Join(root, "linked")))
	for _, invalid := range []string{out, filepath.Join(root, "linked")} {
		_, err := service.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Invalid", RootPath: invalid}})
		require.Error(t, err)
	}

	// Nested roots remain distinct registrations.
	sub := filepath.Join(root, "documents")
	require.NoError(t, os.Mkdir(sub, 0755))
	_, err = service.Create(ctx, &entity.CreateLocationRequest{Location: &entity.Location{Name: "Documents", RootPath: sub}})
	require.NoError(t, err)
}
