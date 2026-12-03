package apis_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestMediaDeletePreservesPhysicalFiles(t *testing.T) {
	// A Volume on a made-up disk has a record, as after its first Archive.
	ctx := context.Background()
	root := t.TempDir()
	_, identity, volumeRoot := executortest.New(t).Add(t, "offline-disk", false)
	executorDB := resourcetest.OpenCatalog(t)
	libraryDB := resourcetest.OpenCatalog(t)
	lib := library.New(libraryDB)
	require.NoError(t, lib.AutoMigrate())
	exe := executor.New(executorDB, lib, nil, nil, executor.Paths{Work: filepath.Join(root, "work")}, executor.Scripts{}, nil)
	require.NoError(t, exe.AutoMigrate())
	api := apis.New(lib, exe, nil)
	stored, err := lib.CreateMedia(ctx, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: "Offline Disk",
		Profile: entity.NewVolumeProfile("serial-1", false), CreatedAtNS: time.Now().UnixNano(),
	})
	require.NoError(t, err)
	userFile := filepath.Join(volumeRoot, "user-file.txt")
	require.NoError(t, os.WriteFile(userFile, []byte("keep"), 0o644))

	// Metadata deletion leaves the user bytes intact.
	_, err = entity.NewMediaServiceClient(domainConnection(t, api)).Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{stored.ID}})
	require.NoError(t, err)
	require.FileExists(t, userFile)
	_, err = lib.GetMedia(ctx, stored.ID)
	require.Error(t, err)
}
