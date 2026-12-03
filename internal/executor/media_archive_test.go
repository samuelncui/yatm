package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestWriteTargetsNumberPathsTheLibraryRecordsForTheMedia(t *testing.T) {
	// A recorded copy whose file is gone from the Media still holds its path, so a second Archive
	// numbers the name instead of failing on the unique Position path.
	ctx := t.Context()
	db := resourcetest.OpenCatalog(t)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	media, err := lib.CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "9ef04c80-e054-41fc-8d7f-ed195eab9b47",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.NoError(t, db.Create(&library.Position{MediaID: media.ID, Path: "docs/gone.txt"}).Error)
	require.NoError(t, db.Create(&library.Position{MediaID: media.ID, Path: "docs", IsDir: true}).Error)

	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "here.txt"), []byte("x"), 0o644))
	exe := New(nil, lib, nil, nil, Paths{}, Scripts{}, nil)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })
	attempt, err := exe.newAttempt(1, nil, nil, entity.MediaKind_MEDIA_KIND_VOLUME)
	require.NoError(t, err)
	session := &mediapkg.FileWriter{}
	session.Namer.Existing = mediapkg.ExistingPath(root, attempt.RecordedPaths(ctx, &mediapkg.Descriptor{ID: media.ID}))
	for name, want := range map[string]string{
		"docs/gone.txt": "docs/gone.1.txt", "docs/here.txt": "docs/here.1.txt", "docs/new.txt": "docs/new.txt",
	} {
		got, err := session.Namer.Resolve(name, "")
		require.NoError(t, err, name)
		require.Equal(t, want, got, name)
	}
}
