package library

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const dryRunFileSnapshot = `{"type":"header","format":"yatm-library-backup","version":1,"entities":["file"]}
{"type":"file","data":{"id":2,"name":"replacement","kind":1,"updated_at_ns":"0"}}
{"type":"end"}
`

func newDryRunLibrary(t *testing.T) *Library {
	t.Helper()
	lib := newJSONLTestLibrary(t)
	createFileRows(t, lib.db, &File{ID: 1, Name: "existing", Mode: 0o644})
	return lib
}

func fileNames(t *testing.T, lib *Library) []string {
	t.Helper()
	var names []string
	require.NoError(t, lib.db.Model(ModelFile).Order("id").Pluck("name", &names).Error)
	return names
}

func legacyDryRunSnapshot(t *testing.T, path string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"files":     []*legacyLibraryFile{{ID: 2, Name: "replacement.txt", Mode: 0o644}},
		"tapes":     []*legacyLibraryTape{{ID: 2, Barcode: "ABC002", CreateTime: time.Unix(100, 0).UTC()}},
		"positions": []*legacyLibraryPosition{{ID: 2, FileID: 2, TapeID: 2, Path: path}},
	})
	require.NoError(t, err)
	return data
}

func TestImportDryRunLeavesCatalogUntouchedAndMatchesRealImport(t *testing.T) {
	ctx := context.Background()
	for name, snapshot := range map[string][]byte{
		"jsonl":  []byte(dryRunFileSnapshot),
		"legacy": legacyDryRunSnapshot(t, "directory/file.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			lib := newDryRunLibrary(t)

			// A dry run reports success and changes nothing, not even Media or Position rows.
			require.ErrorIs(t, lib.Import(ctx, bytes.NewReader(snapshot), true), ErrImportDryRun)
			require.Equal(t, []string{"existing"}, fileNames(t, lib))
			var count int64
			require.NoError(t, lib.db.Model(ModelMedia).Count(&count).Error)
			require.Zero(t, count)
			require.NoError(t, lib.db.Model(ModelPosition).Count(&count).Error)
			require.Zero(t, count)

			// The same input is then accepted by the real import.
			require.NoError(t, lib.Import(ctx, bytes.NewReader(snapshot), false))
			require.NotEqual(t, []string{"existing"}, fileNames(t, lib))
		})
	}
}

func TestImportDryRunRejectsInvalidInputLikeRealImport(t *testing.T) {
	ctx := context.Background()

	// A Media-only replacement may not change the owner of a retained Position.
	other := newJSONLTestLibrary(t)
	require.NoError(t, other.db.Create(&Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "OTHER",
		Profile: entity.NewTapeProfile(nil, "")}).Error)
	var media bytes.Buffer
	require.NoError(t, other.Export(ctx, &media, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA}))

	tests := []struct {
		name     string
		snapshot []byte
		want     string
	}{
		{"record", []byte(strings.Replace(dryRunFileSnapshot, `"id":2,`, `"id":"x",`, 1)), "cannot unmarshal"},
		{"missing end", []byte(strings.TrimSuffix(dryRunFileSnapshot, "{\"type\":\"end\"}\n")), "missing Library end record"},
		{"retained owner", media.Bytes(), "Media-only import changes retained Position owner"},
		{"legacy position path", legacyDryRunSnapshot(t, "../escape"), "path"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			seed := func() *Library {
				lib := newDryRunLibrary(t)
				_, err := lib.CreateMedia(ctx, &Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ORIGINAL",
					Profile: entity.NewTapeProfile(nil, "")})
				require.NoError(t, err)
				require.NoError(t, lib.db.Create(&Position{ID: 1, MediaID: 1, Path: "saved.txt"}).Error)
				return lib
			}
			dry := seed()
			dryErr := dry.Import(ctx, bytes.NewReader(test.snapshot), true)
			require.ErrorContains(t, dryErr, test.want)
			require.Equal(t, []string{"existing"}, fileNames(t, dry))

			realErr := seed().Import(ctx, bytes.NewReader(test.snapshot), false)
			require.EqualError(t, dryErr, realErr.Error())
		})
	}
}

func TestImportDryRunDoesNotTakeTheCatalogWriter(t *testing.T) {
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(t.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(t, lib.PrepareTemporary(t.TempDir()))
	require.NoError(t, lib.AutoMigrate())
	createFileRows(t, catalog.Write, &File{ID: 1, Name: "existing", Mode: 0o644})

	// Hold the only writer: a dry run completes beside it, for both input formats.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx := catalog.Write.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer func() { _ = tx.Rollback().Error }()
	require.NoError(t, tx.Create(&fileRow{Name: "pending", Kind: entity.FileKind_FILE_KIND_DIRECTORY}).Error)

	require.ErrorIs(t, lib.Import(ctx, strings.NewReader(dryRunFileSnapshot), true), ErrImportDryRun)
	require.ErrorIs(t, lib.Import(ctx, bytes.NewReader(legacyDryRunSnapshot(t, "a.txt")), true), ErrImportDryRun)
}
