package apis_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

type contentFixture struct {
	api        *apis.API
	exe        *executor.Executor
	lib        *library.Library
	media      *library.Media
	volumeRoot string
}

func newContentFixture(t *testing.T) *contentFixture {
	// Keep the shared Media/API fixture for inventory and metadata tests.
	t.Helper()
	root := t.TempDir()
	_, identity, volumeRoot := executortest.New(t).Add(t, "fixture", false)
	executorDB := resourcetest.OpenCatalog(t)
	libraryDB := resourcetest.OpenCatalog(t)
	lib := library.New(libraryDB)
	require.NoError(t, lib.AutoMigrate())
	exe := executor.New(executorDB, lib, nil, nil, executor.Paths{
		Work: filepath.Join(root, "work"),
	}, executor.Scripts{}, nil)
	require.NoError(t, exe.AutoMigrate())

	// The fixture Volume is a made-up disk with a Library record, as after its first Archive.
	api := apis.New(lib, exe, nil)
	media, err := lib.CreateMedia(context.Background(), &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: "fixture",
		Profile: entity.NewVolumeProfile("", false), CreatedAtNS: time.Now().UnixNano(),
	})
	require.NoError(t, err)
	return &contentFixture{api: api, exe: exe, lib: lib, media: media, volumeRoot: volumeRoot}
}

func (fixture *contentFixture) addPosition(t *testing.T, relative string, data []byte) {
	// Save a real file and publish its physical Position through Media commit.
	t.Helper()
	ctx := context.Background()
	filename := filepath.Join(fixture.volumeRoot, filepath.FromSlash(relative))
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
	require.NoError(t, os.WriteFile(filename, data, 0o644))
	info, err := os.Stat(filename)
	require.NoError(t, err)
	hash := sha256.Sum256(data)
	media, err := fixture.lib.GetMedia(ctx, fixture.media.ID)
	require.NoError(t, err)
	_, err = fixture.lib.CommitMedia(ctx, media, func(_ context.Context, yield func(*library.MediaFile) error) error {
		return yield(&library.MediaFile{Path: filepath.ToSlash(relative), Size: info.Size(), Mode: info.Mode(),
			ModTime: info.ModTime(), WriteTime: info.ModTime(), Hash: hash[:]})
	})
	require.NoError(t, err)
}

func TestFileByteHTTPRoutesAreRemoved(t *testing.T) {
	// No former original, observed-file or Position route may expose file bytes.
	router := apis.New(nil, nil, nil).Uploader()
	for _, path := range []string{"/content", "/content/1", "/originals/1", "/locations/1/content"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(method+" "+path, func(t *testing.T) {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
				require.Equal(t, http.StatusNotFound, response.Code)
			})
		}
	}
}

func TestLibraryJSONLHTTPExportRemainsAvailable(t *testing.T) {
	// Metadata transfer remains available independently of file-byte transfer.
	db := resourcetest.OpenCatalog(t)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())

	// The retained HTTP endpoint streams the Library backup format.
	response := httptest.NewRecorder()
	apis.New(lib, nil, nil).Uploader().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/library/_export", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, library.JSONLContentType, response.Header().Get("Content-Type"))
	require.True(t, strings.HasPrefix(response.Body.String(), `{"type":"header","format":"yatm-library-backup"`))
}
