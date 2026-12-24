package library

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm/clause"
)

// These tests state Catalog behavior that a database dialect could change. They run on SQLite and,
// when YATM_TEST_POSTGRES_DSN names a server, on PostgreSQL.

func TestCatalogNamesCompareByteForByte(t *testing.T) {
	// Names differing in case, accents or Unicode normalization are distinct siblings.
	db, lib := newTestLibrary(t)
	names := []string{"resume.txt", "Resume.txt", "RESUME.txt", "résumé.txt", "résumé.txt",
		"Résumé.txt", "照片.jpg", "ß", "ss", "resume.txt ", "resume.txt  ", " resume.txt"}
	for _, name := range names {
		createFileRows(t, db, &File{Name: name, Kind: entity.FileKind_FILE_KIND_REGULAR})
	}
	listed := make([]string, 0, len(names))
	for _, file := range listTestChildren(t, lib, 0) {
		listed = append(listed, file.Name)
	}
	require.ElementsMatch(t, names, listed)

	// Only the identical name collides.
	require.Error(t, createFileRow(db, &File{Name: "résumé.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}))
}

func TestCatalogPathUniquenessCoversTheFullPath(t *testing.T) {
	// Two paths sharing far more than an index prefix are distinct; only identical paths collide.
	db, lib := newTestLibrary(t)
	shared := strings.Repeat(strings.Repeat("p", 250)+"/", 4)
	require.Greater(t, len(shared), 750)

	// Originals are unique per Location.
	for _, original := range []*FileLocation{
		{FileID: 1, LocationID: 1, Path: shared + "a"},
		{FileID: 2, LocationID: 1, Path: shared + "b"},
		{FileID: 3, LocationID: 2, Path: shared + "a"},
	} {
		require.NoError(t, db.Create(original).Error)
	}
	require.Error(t, db.Create(&FileLocation{FileID: 4, LocationID: 1, Path: shared + "a"}).Error)

	// Positions are unique per Media, and an ignored conflict on their unique index writes nothing.
	position := func(path string, size int64) *Position {
		return &Position{MediaID: 1, Path: path, Size: size}
	}
	require.NoError(t, db.Create(position(shared+"a", 1)).Error)
	require.NoError(t, db.Create(position(shared+"b", 1)).Error)
	require.Error(t, db.Create(position(shared+"a", 2)).Error)
	ignored := db.Clauses(clause.OnConflict{DoNothing: true}).Create(position(shared+"a", 3))
	require.NoError(t, ignored.Error)
	require.Zero(t, ignored.RowsAffected)
	var stored []Position
	require.NoError(t, db.Where("is_dir = ?", false).Order("path").Find(&stored).Error)
	require.Len(t, stored, 2)
	require.Equal(t, shared+"a", stored[0].Path)
	require.EqualValues(t, 1, stored[0].Size)

	// Location roots are unique per Executor.
	ctx := context.Background()
	root := "/" + shared
	require.NoError(t, lib.CreateLocation(ctx, &Location{Name: "First", ExecutorID: "local", RootPath: root + "a"}))
	require.NoError(t, lib.CreateLocation(ctx, &Location{Name: "Second", ExecutorID: "local", RootPath: root + "b"}))
	require.Error(t, lib.CreateLocation(ctx, &Location{Name: "Third", ExecutorID: "local", RootPath: root + "a"}))
	require.ErrorContains(t, lib.CreateLocation(ctx, &Location{Name: "Long", ExecutorID: "local",
		RootPath: "/" + strings.Repeat("r", entity.MaxPathBytes)}), "invalid Location root path")
}

func TestCatalogNamePagesFollowByteOrder(t *testing.T) {
	// Keyset pages over names visit every row once, in the byte order Go sorts strings in.
	db, _ := newTestLibrary(t)
	names := []string{"b", "B", "a", "a b", "a-b", "a0", "Z", "e", "é", "é", "照片", "_x", "~x"}
	for index, name := range names {
		require.NoError(t, db.Create(&FileLocation{FileID: int64(index + 1), LocationID: 1, Path: name}).Error)
	}
	var listed []string
	after := ""
	for {
		var page []string
		require.NoError(t, db.Model(&FileLocation{}).Where("location_id = ? AND parent_id = ? AND name > ?", 1, 0, after).
			Order("name").Limit(3).Pluck("name", &page).Error)
		if len(page) == 0 {
			break
		}
		listed = append(listed, page...)
		after = page[len(page)-1]
	}
	slices.Sort(names)
	require.Equal(t, names, listed)
}

func TestConcurrentMkdirCreatesOneDirectory(t *testing.T) {
	// Concurrent requests for one missing path all resolve to the single directory created.
	_, lib := newTestLibrary(t)
	const writers = 8
	ids := make([]int64, writers)
	var group errgroup.Group
	for index := range writers {
		group.Go(func() error {
			dir, err := lib.MkdirAll(context.Background(), 0, "shared/child", 0o755)
			if err != nil {
				return err
			}
			ids[index] = dir.ID
			return nil
		})
	}
	require.NoError(t, group.Wait())
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	children := listTestChildren(t, lib, 0)
	require.Len(t, children, 1)
	require.Equal(t, "shared", children[0].Name)
	require.Len(t, listTestChildren(t, lib, children[0].ID), 1)
}

// Rows an import writes with their IDs do not take the IDs of rows created later.
func TestCatalogCreatesRowsAfterAnImport(t *testing.T) {
	ctx := context.Background()
	_, source := newTestLibrary(t)
	media, err := source.CommitMedia(ctx, testTapeMedia("ABC001"), mediaFileSource(testLTFSFile("a.txt", 1, time.Time{}, nil)))
	require.NoError(t, err)
	_, err = source.CreateArchiveFile(ctx, "selected.txt")
	require.NoError(t, err)
	require.NoError(t, source.CreateLocation(ctx, &Location{Name: "Disk", ExecutorID: "local", RootPath: "/imported"}))
	var exported bytes.Buffer
	require.NoError(t, source.Export(ctx, &exported, allEntityTypes()))

	_, target := newTestLibrary(t)
	require.NoError(t, target.Import(ctx, &exported, false))
	created, err := target.CommitMedia(ctx, testTapeMedia("ABC002"), mediaFileSource(testLTFSFile("b.txt", 1, time.Time{}, nil)))
	require.NoError(t, err)
	require.Greater(t, created.ID, media.ID)
	_, err = target.CreateArchiveFile(ctx, "later.txt")
	require.NoError(t, err)
	require.NoError(t, target.CreateLocation(ctx, &Location{Name: "Other", ExecutorID: "local", RootPath: "/other"}))
}

// An export reads one snapshot, so a row written while it streams is in none of its pages.
func TestPostgresExportReadsOneSnapshot(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	if db.Dialector.Name() != "postgres" {
		t.Skip("PostgreSQL only")
	}
	createFileRows(t, db, &File{Name: "before", Kind: entity.FileKind_FILE_KIND_REGULAR})

	var exported bytes.Buffer
	wrote := false
	require.NoError(t, lib.Export(ctx, writerFunc(func(data []byte) (int, error) {
		// The first File record follows the first read of the transaction.
		if !wrote && bytes.Contains(data, []byte(`"type":"file"`)) {
			wrote = true
			createFileRows(t, db, &File{Name: "during", Kind: entity.FileKind_FILE_KIND_REGULAR})
		}
		return exported.Write(data)
	}), allEntityTypes()))
	require.Contains(t, exported.String(), `"before"`)
	require.NotContains(t, exported.String(), `"during"`)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(data []byte) (int, error) { return f(data) }

func allEntityTypes() []entity.LibraryEntityType {
	types := make([]entity.LibraryEntityType, 0, len(entity.LibraryEntityType_name))
	for value := range entity.LibraryEntityType_name {
		if value != int32(entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_UNSPECIFIED) {
			types = append(types, entity.LibraryEntityType(value))
		}
	}
	return types
}
