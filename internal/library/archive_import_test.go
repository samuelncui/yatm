package library

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestImportArchivePositionSelectionExpandsDirectoriesInPages(t *testing.T) {
	// Register the Media before recording the selected inventory range.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "9ef04c80-e054-41fc-8d7f-ed195eab9b47", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)

	// Include more than one database page, an unsigned descendant and a LIKE wildcard in the root name.
	directory := &Position{MediaID: media.ID, Path: "folder_/", IsDir: true}
	require.NoError(t, db.Create(directory).Error)
	var selectedChild *Position
	for index := 0; index < batchSize+2; index++ {
		position := &Position{MediaID: media.ID, Path: fmt.Sprintf("folder_/%04d.txt", index),
			Signature: []byte(fmt.Sprintf("signature-%04d", index)), Size: int64(index), FileDetail: &entity.PositionFile{Mode: 0o644}}
		require.NoError(t, db.Create(position).Error)
		if index == 0 {
			selectedChild = position
		}
	}
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folder_/unknown.txt", FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folderX/outside.txt", Signature: []byte("outside"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folder_extra/outside.txt", Signature: []byte("outside-prefix"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)

	// Shared parents count once across pages, and a report leaves no catalog or workset behind.
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	preview, err := lib.ImportArchivePositionSelection(ctx, []int64{selectedChild.ID, directory.ID}, nil, true)
	require.NoError(t, err)
	require.EqualValues(t, batchSize+2, preview.Files)
	require.EqualValues(t, 3, preview.Directories)
	var nodes int64
	require.NoError(t, db.Model(ModelFile).Count(&nodes).Error)
	require.Zero(t, nodes)
	entries, err := os.ReadDir(temp)
	require.NoError(t, err)
	require.Empty(t, entries)

	// The selected child is covered by the directory root and must not be imported twice.
	result, err := lib.ImportArchivePositionSelection(ctx, []int64{selectedChild.ID, directory.ID}, nil, false)
	require.NoError(t, err)
	require.Equal(t, int64(batchSize+2), result.Files)
	require.Equal(t, int64(1), result.SkippedFiles)
	require.Equal(t, preview.Directories, result.Directories)
	var regular int64
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&regular).Error)
	require.Equal(t, int64(batchSize+2), regular, "every admitted entry creates one File")
	var versions int64
	require.NoError(t, db.Model(new(FileVersion)).Count(&versions).Error)
	require.Equal(t, int64(batchSize+2), versions)
}

func TestImportArchivePositionSelectionTreatsDirectoryPathsAsSegments(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "77caf707-2ea7-4a31-8789-f2dc8ce37d60", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	directory := &Position{MediaID: media.ID, Path: "foo", IsDir: true}
	require.NoError(t, db.Create(directory).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "foo/inside.txt", Signature: []byte("inside"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "foobar/outside.txt", Signature: []byte("outside"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "FOO/other-case.txt", Signature: []byte("other-case"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)

	result, err := lib.ImportArchivePositionSelection(ctx, []int64{directory.ID}, nil, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), result.Files)
	var files []*fileRow
	require.NoError(t, db.Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Find(&files).Error)
	require.Len(t, files, 1)
	require.Equal(t, "inside.txt", files[0].Name)
}

func TestImportArchivePositionSelectionRejectsUnsignedExplicitFileAtomically(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "961b2cf8-902b-48f7-b0b2-44df82124fda", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	valid := &Position{MediaID: media.ID, Path: "valid.txt", Signature: []byte("valid"), FileDetail: &entity.PositionFile{Mode: 0o644}}
	unknown := &Position{MediaID: media.ID, Path: "unknown.txt", FileDetail: &entity.PositionFile{Mode: 0o644}}
	require.NoError(t, db.Create(valid).Error)
	require.NoError(t, db.Create(unknown).Error)

	// A bad explicit root rejects the complete request instead of publishing a partial logical import.
	_, err = lib.ImportArchivePositionSelection(ctx, []int64{valid.ID, unknown.ID}, nil, false)
	require.ErrorContains(t, err, "has no archived content identity")
	var versions int64
	require.NoError(t, db.Model(new(FileVersion)).Count(&versions).Error)
	require.Zero(t, versions)
}

func TestImportArchivePositionSelectionDryRunReportsWithoutWriting(t *testing.T) {
	// Record signed and unsigned inventory beneath one selected directory.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "2f0a6bd8-2f1b-4a53-9f0c-6b0f3f9a1c2d", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	directory := &Position{MediaID: media.ID, Path: "folder/", IsDir: true}
	require.NoError(t, db.Create(directory).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folder/saved.txt", Signature: []byte("saved"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folder/second.txt", Signature: []byte("second"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "folder/unknown.txt", FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)

	// The report must match the real admission while leaving every table untouched.
	preview, err := lib.ImportArchivePositionSelection(ctx, []int64{directory.ID}, nil, true)
	require.NoError(t, err)
	require.Equal(t, int64(2), preview.Files)
	require.Equal(t, int64(1), preview.SkippedFiles)
	require.Equal(t, int64(3), preview.Directories)
	var files, versions, nodes int64
	require.NoError(t, db.Model(ModelFile).Count(&files).Error)
	require.NoError(t, db.Model(new(FileVersion)).Count(&versions).Error)
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_DIRECTORY).Count(&nodes).Error)
	require.Zero(t, files+versions+nodes)

	// Apply the same selection and retain its exact catalog cardinality.
	applied, err := lib.ImportArchivePositionSelection(ctx, []int64{directory.ID}, nil, false)
	require.NoError(t, err)
	require.Equal(t, preview.Files, applied.Files)
	require.Equal(t, preview.SkippedFiles, applied.SkippedFiles)
	require.Equal(t, preview.Directories, applied.Directories)
	require.NoError(t, db.Model(ModelFile).Count(&files).Error)
	require.NoError(t, db.Model(new(FileVersion)).Count(&versions).Error)
	require.Equal(t, int64(5), files)
	require.Equal(t, int64(2), versions)

	// Admitting the same recorded content again adds nothing and reports it as existing.
	repeated, err := lib.ImportArchivePositionSelection(ctx, []int64{directory.ID}, nil, false)
	require.NoError(t, err)
	require.Zero(t, repeated.Files)
	require.Equal(t, int64(2), repeated.ExistingFiles)
	require.Zero(t, repeated.Directories)
	require.Zero(t, repeated.SkippedUnsigned, "a signed existing descendant is not an unsigned-only selection")
	var repeatedFiles, repeatedVersions int64
	require.NoError(t, db.Model(ModelFile).Count(&repeatedFiles).Error)
	require.NoError(t, db.Model(new(FileVersion)).Count(&repeatedVersions).Error)
	require.Equal(t, files, repeatedFiles)
	require.Equal(t, versions, repeatedVersions)
}

func TestImportArchivePositionSelectionScopesByMedia(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	selected, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "5c2f1de0-0f4e-4c6f-9f1c-2b8f0d5a7e31", Name: "Selected",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	other, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "8a17b6c4-9d2e-4f31-8a5b-1c9e0f2d3a45", Name: "Other",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: selected.ID, Path: "kept/", IsDir: true}).Error)
	require.NoError(t, db.Create(&Position{MediaID: selected.ID, Path: "kept/file.txt", Signature: []byte("kept"), FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	outside := &Position{MediaID: other.ID, Path: "outside.txt", Signature: []byte("outside"), FileDetail: &entity.PositionFile{Mode: 0o644}}
	require.NoError(t, db.Create(outside).Error)

	// A root from another Media rejects the request instead of silently narrowing the selection.
	_, err = lib.ImportArchivePositionSelection(ctx, []int64{outside.ID}, &selected.ID, false)
	require.ErrorContains(t, err, "belongs to another Media")
	var files int64
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&files).Error)
	require.Zero(t, files)

	// Without an explicit root the Media's own top-level directories supply the selection.
	applied, err := lib.ImportArchivePositionSelection(ctx, nil, &selected.ID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), applied.Files)
}

func TestImportArchivePositionSelectionRejectsUnusableReadyOperations(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "d4c9a1f7-3b52-4e8a-9c60-7f1d2e3b4a58", Name: "Empty",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)

	// An invalid scope, empty selection and Media without recorded roots are all explicit errors.
	invalid := int64(0)
	_, err = lib.ImportArchivePositionSelection(ctx, nil, &invalid, true)
	require.ErrorContains(t, err, "Media ID is invalid")
	_, err = lib.ImportArchivePositionSelection(ctx, nil, nil, true)
	require.ErrorContains(t, err, "select between 1 and 1000 archive positions")
	_, err = lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.ErrorContains(t, err, "no recorded top-level directory")
	var files int64
	require.NoError(t, db.Model(ModelFile).Count(&files).Error)
	require.Zero(t, files)
}

func TestImportArchivePositionSelectionSkipsExplicitlyAdmittedContent(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "0f0d1c2b-3a4e-4d5f-8b6a-7c8d9e0f1a2b", Name: "Offline Disk",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "manual/", IsDir: true}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "manual/added.txt", Signature: []byte("added"), Size: 5, FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "dataset/", IsDir: true}).Error)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "dataset/changed.txt", Signature: []byte("changed"), Size: 6, FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	manualRoot := new(Position)
	require.NoError(t, db.Where("media_id = ? AND path = ?", media.ID, "manual/").First(manualRoot).Error)

	first, err := lib.ImportArchivePositionSelection(ctx, []int64{manualRoot.ID}, &media.ID, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), first.Files)

	// The Media-scoped admission must recognize the File the explicit root just created.
	second, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), second.ExistingFiles)
	require.Equal(t, int64(1), second.Files)
	var files []*fileRow
	require.NoError(t, db.Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Order("name").Find(&files).Error)
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.Name)
	}
	require.Equal(t, []string{"added.txt"}, names)
}

func TestImportArchivePositionSelectionReusesCollisionPaths(t *testing.T) {
	for _, parentCollision := range []bool{false, true} {
		t.Run(map[bool]string{false: "directory at leaf", true: "regular File at parent"}[parentCollision], func(t *testing.T) {
			// Existing organization requires the ordinary import naming rules to choose a suffix.
			ctx := context.Background()
			db, lib := newTestLibrary(t)
			media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
				Identity: "31d01aad-8835-4412-a1ca-b6f1f658b154", Name: "Archive",
				Profile: entity.NewVolumeProfile("", false)})
			require.NoError(t, err)
			parent, err := lib.MkdirAll(ctx, Root.ID, "Unforged/"+media.Identity, 0755)
			require.NoError(t, err)
			physicalPath, logicalPath := "saved.txt", "Unforged/"+media.Identity+"/saved.1.txt"
			if parentCollision {
				require.NoError(t, lib.SaveFile(ctx, &File{ParentID: parent.ID, Name: "folder", Kind: entity.FileKind_FILE_KIND_REGULAR}))
				physicalPath, logicalPath = "folder/saved.txt", "Unforged/"+media.Identity+"/folder.1/saved.txt"
			} else {
				_, err := lib.MkdirAll(ctx, parent.ID, "saved.txt", 0755)
				require.NoError(t, err)
			}
			copy := &Position{MediaID: media.ID, Path: physicalPath, Signature: []byte("saved"), Size: 5, FileDetail: &entity.PositionFile{Mode: 0644}}
			require.NoError(t, db.Create(copy).Error)

			// A directory is not saved content; the first admission must create the selected File.
			preview, err := lib.ImportArchivePositionSelection(ctx, []int64{copy.ID}, nil, true)
			require.NoError(t, err)
			require.EqualValues(t, 1, preview.Files)
			require.Zero(t, preview.ExistingFiles)
			if parentCollision {
				require.EqualValues(t, 1, preview.Directories)
			} else {
				require.Zero(t, preview.Directories)
			}
			applied, err := lib.ImportArchivePositionSelection(ctx, []int64{copy.ID}, nil, false)
			require.NoError(t, err)
			require.EqualValues(t, 1, applied.Files)
			require.Equal(t, preview.Directories, applied.Directories)
			file, err := lib.GetByPath(ctx, Root.ID, logicalPath)
			require.NoError(t, err)
			require.NotNil(t, file)
			require.Equal(t, entity.FileKind_FILE_KIND_REGULAR, file.Kind)

			// Report and write resolve the same suffixed path without admitting another copy.
			for _, dryRun := range []bool{true, false} {
				repeated, err := lib.ImportArchivePositionSelection(ctx, []int64{copy.ID}, nil, dryRun)
				require.NoError(t, err)
				require.Zero(t, repeated.Files)
				require.EqualValues(t, 1, repeated.ExistingFiles)
				require.Zero(t, repeated.Directories)
			}
			var versions int64
			require.NoError(t, db.Model(&FileVersion{}).Count(&versions).Error)
			require.EqualValues(t, 1, versions)
		})
	}
}

func TestImportArchivePositionSelectionContinuesAfterAnInterruptedBatch(t *testing.T) {
	// Two Libraries record the same Media. A held File sends Media directory "a" into the "a.1" the
	// first batch creates, and z/dup repeats the first copy's content.
	ctx := context.Background()
	prepare := func(t *testing.T) (*gorm.DB, *Library, *Media) {
		db, lib := newTestLibrary(t)
		media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "interrupted")
		saveParityFile(t, db, lib, "Unforged/interrupted/a", "")
		// The first batch holds only a.1; the second continues a.1 and then enters it again as "a".
		var copies []parityCopy
		for index := 0; index < archiveImportBatchSize+100; index++ {
			copies = append(copies, parityCopy{fmt.Sprintf("a.1/f%06d", index), fmt.Sprintf("F%d", index)})
		}
		for index := 0; index < 100; index++ {
			copies = append(copies, parityCopy{fmt.Sprintf("a/g%06d", index), fmt.Sprintf("G%d", index)})
		}
		recordParityCopies(t, db, media, append(copies, parityCopy{"z/dup", "F0"})...)
		return db, lib, media
	}
	// One uninterrupted admission.
	db, lib, media := prepare(t)
	whole, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.NoError(t, err)
	require.Equal(t, [5]int64{archiveImportBatchSize + 200, 1, 0, 1, 0}, archiveImportCounts(whole))
	want := admittedTree(t, db, lib)

	// Fail the second batch's first statement of saved content, after the first batch committed.
	db, lib, media = prepare(t)
	callback, attempts := "test:archive-import-interrupted", 0
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "FileVersion" {
			if attempts++; attempts == archiveImportBatchSize/positionBatchSize+1 {
				tx.AddError(fmt.Errorf("injected admission interruption"))
			}
		}
	}))
	interrupted, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.ErrorContains(t, err, "injected admission interruption")
	require.Nil(t, interrupted)
	require.NoError(t, db.Callback().Create().Remove(callback))
	var regular int64
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&regular).Error)
	require.EqualValues(t, archiveImportBatchSize+1, regular, "the first batch and the held File remain")

	// The repeat counts the first batch as existing, reuses its directory and ends where one run does.
	report, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.NoError(t, err)
	repeated, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.NoError(t, err)
	require.Equal(t, [5]int64{200, 0, 0, archiveImportBatchSize + 1, 0}, archiveImportCounts(repeated))
	require.Equal(t, archiveImportCounts(repeated), archiveImportCounts(report))
	require.Equal(t, want, admittedTree(t, db, lib))
}

// admittedTree lists every File by logical path, kind and saved signature, independently of IDs.
func admittedTree(t *testing.T, db *gorm.DB, lib *Library) []string {
	t.Helper()
	var rows []*fileRow
	require.NoError(t, db.Find(&rows).Error)
	paths, err := lib.ReadFilePaths(context.Background(), fileViews(rows))
	require.NoError(t, err)
	var versions []*FileVersion
	require.NoError(t, db.Find(&versions).Error)
	signatures := make(map[int64]string, len(versions))
	for _, version := range versions {
		signatures[version.FileID] = string(version.Signature)
	}
	listed := make([]string, 0, len(rows))
	for _, row := range rows {
		listed = append(listed, fmt.Sprintf("%s %d %s", paths[row.ID], row.Kind, signatures[row.ID]))
	}
	sort.Strings(listed)
	return listed
}

func TestImportArchivePositionSelectionRepeatsADeadlockedBatch(t *testing.T) {
	// A MySQL deadlock rolls the batch back and runs it again; the repeat builds its rows afresh and
	// admits what one undisturbed admission does.
	ctx := context.Background()
	prepare := func(t *testing.T) (*gorm.DB, *Library, *Media) {
		db, lib := newTestLibrary(t)
		media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "deadlocked")
		saveParityFile(t, db, lib, "Unforged/deadlocked/a", "")
		recordParityCopies(t, db, media, parityCopy{"a/one", "1"}, parityCopy{"a/two", "2"}, parityCopy{"b/three", "3"})
		return db, lib, media
	}
	db, lib, media := prepare(t)
	whole, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.NoError(t, err)

	deadlocked, deadlockedLib, deadlockedMedia := prepare(t)
	versions, files := deadlockOnce(t, deadlocked, "file_versions"), deadlockOnce(t, deadlocked, "files")
	repeated, err := deadlockedLib.ImportArchivePositionSelection(ctx, nil, &deadlockedMedia.ID, false)
	require.NoError(t, err)
	require.Equal(t, [][]int64{{0, 0, 0}, {0, 0, 0}}, *versions)
	for _, inserted := range *files {
		require.Equal(t, make([]int64, len(inserted)), inserted)
	}
	require.Equal(t, whole, repeated)
	require.Equal(t, admittedTree(t, db, lib), admittedTree(t, deadlocked, deadlockedLib))
}

func TestImportArchivePositionSelectionPrunesDescendantsAfterInterleavedSiblings(t *testing.T) {
	// "a-b" sorts between "a" and "a/c"; the selected directory still covers its descendant.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "0f8e3d52-1c56-4d0e-9a3b-6b1e2f0c9d11", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	directory := &Position{MediaID: media.ID, Path: "a", IsDir: true}
	sibling := &Position{MediaID: media.ID, Path: "a-b", Signature: []byte("sibling"), FileDetail: &entity.PositionFile{Mode: 0o644}}
	nested := &Position{MediaID: media.ID, Path: "a/c", Signature: []byte("nested"), FileDetail: &entity.PositionFile{Mode: 0o644}}
	for _, row := range []*Position{directory, sibling, nested} {
		require.NoError(t, db.Create(row).Error)
	}

	result, err := lib.ImportArchivePositionSelection(ctx, []int64{directory.ID, sibling.ID, nested.ID}, nil, false)
	require.NoError(t, err)
	require.Equal(t, int64(2), result.Files)
	require.Zero(t, result.ExistingFiles)
}

func TestImportArchivePositionSelectionKeepsTheStoredNameOfEveryCopy(t *testing.T) {
	// A Scan of a Volume without Library records found one marked compressed copy and one original
	// that merely carries a compression suffix; both Files keep the stored name.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "5b6bbf0e-2f43-4f0e-9c55-2a7a2f1e8c11", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	stored := int64(1200)
	compressed := &Position{MediaID: media.ID, Path: "set/report.txt.yatm.zst", StoredSize: &stored, StorageMetadata: &entity.StorageMetadata{Compression: "zstd"},
		Signature: []byte("report"), Size: 8192, FileDetail: &entity.PositionFile{Mode: 0o644}}
	unmarked := &Position{MediaID: media.ID, Path: "set/original.yatm.lz4", Signature: []byte("original"), Size: 64,
		FileDetail: &entity.PositionFile{Mode: 0o644}}
	require.NoError(t, db.Create(compressed).Error)
	require.NoError(t, db.Create(unmarked).Error)

	result, err := lib.ImportArchivePositionSelection(ctx, []int64{compressed.ID, unmarked.ID}, nil, false)
	require.NoError(t, err)
	require.EqualValues(t, 2, result.Files)

	// The compressed copy's File keeps the stored name with the uncompressed size, as does the original.
	file, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/set/report.txt.yatm.zst")
	require.NoError(t, err)
	require.NotNil(t, file)
	var version FileVersion
	require.NoError(t, db.Where("file_id = ?", file.ID).First(&version).Error)
	require.EqualValues(t, 8192, version.Size)
	require.Equal(t, []byte("report"), version.Signature)
	var kept Position
	require.NoError(t, db.First(&kept, compressed.ID).Error)
	require.Equal(t, "set/report.txt.yatm.zst", kept.Path)
	original, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/set/original.yatm.lz4")
	require.NoError(t, err)
	require.NotNil(t, original)
	unsuffixed, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/set/report.txt")
	require.True(t, unsuffixed == nil || err != nil, "no File drops the compressed copy's suffix")
}

func TestImportArchivePositionSelectionCountsHeldSignaturesWhereverTheFileLives(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "7c1d5e0a-3b52-4f0b-8f16-0d5a3f7a9e21", Name: "Display",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	held := &Position{MediaID: media.ID, Path: "dir/held.txt", Signature: []byte("held"), Size: 4, FileDetail: &entity.PositionFile{Mode: 0644}}
	fresh := &Position{MediaID: media.ID, Path: "dir/fresh.txt", Signature: []byte("fresh"), Size: 5, FileDetail: &entity.PositionFile{Mode: 0644}}
	for _, row := range []*Position{{MediaID: media.ID, Path: "dir", IsDir: true}, held, fresh} {
		require.NoError(t, db.Create(row).Error)
	}

	// A File organized elsewhere already holds the first copy's signature.
	elsewhere, err := lib.MkdirAll(ctx, Root.ID, "Organized", 0755)
	require.NoError(t, err)
	file := &File{ParentID: elsewhere.ID, Name: "renamed.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(ctx, file))
	require.NoError(t, db.Create(&FileVersion{FileID: file.ID, Signature: held.Signature, Size: 4}).Error)

	preview, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.NoError(t, err)
	applied, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.NoError(t, err)
	require.Equal(t, preview.Files, applied.Files)
	require.EqualValues(t, 1, applied.Files)
	require.EqualValues(t, 1, applied.ExistingFiles)
	require.EqualValues(t, 3, applied.Directories, "Unforged, the Media identity directory and dir")
	imported, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/dir/fresh.txt")
	require.NoError(t, err)
	require.NotNil(t, imported)
	missing, err := lib.GetByPath(ctx, Root.ID, "Unforged/"+media.Identity+"/dir/held.txt")
	require.True(t, missing == nil || err != nil)
}

func TestImportArchivePositionSelectionCreatesOneFileForEqualContent(t *testing.T) {
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: "c4f6b1de-5a0e-4d3c-9b7a-2e8f1a6d0c35", Name: "Archive",
		Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "dir", IsDir: true}).Error)
	for _, path := range []string{"dir/first.txt", "dir/second.txt"} {
		require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: path, Signature: []byte("same"), Size: 4,
			FileDetail: &entity.PositionFile{Mode: 0644}}).Error)
	}

	// The second copy finds the version the first one just created, in the dry run and the real run alike.
	preview, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.NoError(t, err)
	var files int64
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&files).Error)
	require.Zero(t, files)
	applied, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
	require.NoError(t, err)
	for _, result := range []*ArchiveImportResult{preview, applied} {
		require.EqualValues(t, 1, result.Files)
		require.EqualValues(t, 1, result.ExistingFiles)
	}
	require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&files).Error)
	require.EqualValues(t, 1, files)
	var versions int64
	require.NoError(t, db.Model(new(FileVersion)).Count(&versions).Error)
	require.EqualValues(t, 1, versions)
}

// parityCopy is a regular copy to record; an empty signature leaves it unsigned.
type parityCopy struct{ path, signature string }

// recordParityCopies records regular copies with their derived directories, as a Media commit
// does, and returns every recorded Position ID by path.
func recordParityCopies(t *testing.T, db *gorm.DB, media *Media, copies ...parityCopy) map[string]int64 {
	t.Helper()
	directories := make(map[string]bool)
	positions := make([]*Position, 0, len(copies))
	for _, copy := range copies {
		position := &Position{MediaID: media.ID, Path: copy.path, Size: int64(len(copy.signature)), FileDetail: &entity.PositionFile{Mode: 0o644}}
		if copy.signature != "" {
			position.Signature = []byte(copy.signature)
		}
		positions = append(positions, position)
		for directory := path.Dir(copy.path); directory != "."; directory = path.Dir(directory) {
			directories[directory+"/"] = true
		}
	}
	for directory := range directories {
		positions = append(positions, &Position{MediaID: media.ID, Path: directory, IsDir: true})
	}
	require.NoError(t, db.CreateInBatches(positions, positionBatchSize).Error)
	ids := make(map[string]int64, len(positions))
	for _, position := range positions {
		ids[position.Path] = position.ID
	}
	return ids
}

func createParityMedia(t *testing.T, lib *Library, kind entity.MediaKind, identity string) *Media {
	t.Helper()
	profile := entity.NewVolumeProfile("", false)
	if kind == entity.MediaKind_MEDIA_KIND_DISC {
		profile = entity.NewDiscProfile(identity)
	}
	media, err := lib.CreateMedia(context.Background(), &Media{Kind: kind, Identity: identity, Name: identity, Profile: profile})
	require.NoError(t, err)
	return media
}

// saveParityFile creates a regular File at logicalPath, with a version when signature is set.
func saveParityFile(t *testing.T, db *gorm.DB, lib *Library, logicalPath, signature string) {
	t.Helper()
	parent, err := lib.MkdirAll(context.Background(), Root.ID, path.Dir(logicalPath), 0o755)
	require.NoError(t, err)
	file := &File{ParentID: parent.ID, Name: path.Base(logicalPath), Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(context.Background(), file))
	if signature != "" {
		require.NoError(t, db.Create(&FileVersion{FileID: file.ID, Signature: []byte(signature), Size: int64(len(signature))}).Error)
	}
}

func TestImportArchivePositionSelectionReportMatchesAdmission(t *testing.T) {
	// Each case returns the selection to admit; want lists Files, Directories, SkippedFiles,
	// ExistingFiles and SkippedUnsigned as the admission reports them.
	type selection struct {
		ids     []int64
		mediaID *int64
	}
	cases := []struct {
		name    string
		prepare func(t *testing.T, db *gorm.DB, lib *Library) selection
		want    [5]int64
	}{{
		name: "the first copy of equal content decides its directories",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "first-copy")
			recordParityCopies(t, db, media, parityCopy{"set/a/x.txt", "S"}, parityCopy{"set/z/y.txt", "S"},
				parityCopy{"set/b/c/w.txt", "T"}, parityCopy{"set/b/v.txt", "T"}, parityCopy{"set/m.txt", "U"})
			return selection{mediaID: &media.ID}
		},
		// Unforged, first-copy, set, a, b and c; set/z holds only a later copy.
		want: [5]int64{3, 6, 0, 2, 0},
	}, {
		name: "roots are admitted with each directory before its siblings and by Media",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			first := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "first-media")
			second := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "second-media")
			a := recordParityCopies(t, db, first, parityCopy{"a/sub/c", "S"}, parityCopy{"a-b", "S"})
			b := recordParityCopies(t, db, second, parityCopy{"x/y", "S"}, parityCopy{"x/z/u", "V"})
			return selection{ids: []int64{b["x/"], a["a-b"], a["a/"]}}
		},
		// a/sub/c precedes a-b although "a-b" sorts first, and the first Media precedes the second.
		want: [5]int64{2, 7, 0, 2, 0},
	}, {
		name: "held content and unsigned copies",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			saveParityFile(t, db, lib, "Organized/kept.txt", "H")
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "held")
			ids := recordParityCopies(t, db, media, parityCopy{"d/held.txt", "H"}, parityCopy{"d/new.txt", "N"},
				parityCopy{"d/unknown.txt", ""}, parityCopy{"held-only/h.txt", "H"}, parityCopy{"unsigned/u.txt", ""})
			return selection{ids: []int64{ids["d/"], ids["held-only/"], ids["unsigned/"]}}
		},
		want: [5]int64{1, 3, 2, 2, 1},
	}, {
		name: "nested directories shared across pages",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "nested")
			copies := []parityCopy{{"n/p/r/1.txt", "R1"}, {"n/p/r/2.txt", "R2"}, {"n/s.txt", "S"}}
			for index := 0; index < batchSize+5; index++ {
				copies = append(copies, parityCopy{fmt.Sprintf("n/p/q/%04d.txt", index), fmt.Sprintf("Q%d", index)})
			}
			recordParityCopies(t, db, media, copies...)
			return selection{mediaID: &media.ID}
		},
		want: [5]int64{batchSize + 8, 6, 0, 0, 0},
	}, {
		name: "existing Unforged directories",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "existing")
			_, err := lib.MkdirAll(context.Background(), Root.ID, "Unforged/existing/keep/old", 0o755)
			require.NoError(t, err)
			recordParityCopies(t, db, media, parityCopy{"keep/old/new.txt", "N1"}, parityCopy{"keep/fresh/f.txt", "N2"},
				parityCopy{"other/o.txt", "N3"})
			return selection{mediaID: &media.ID}
		},
		want: [5]int64{3, 2, 0, 0, 0},
	}, {
		name: "numbered directories merge",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "merge")
			saveParityFile(t, db, lib, "Unforged/merge/a", "")
			recordParityCopies(t, db, media, parityCopy{"a/x.txt", "N1"}, parityCopy{"a/sub/z.txt", "N2"}, parityCopy{"a.1/y.txt", "N3"})
			return selection{mediaID: &media.ID}
		},
		// The held File "a" sends Media directory "a" to the "a.1" that "a.1/y.txt" just created,
		// which then also receives a/sub.
		want: [5]int64{3, 2, 0, 0, 0},
	}, {
		name: "a numbered File moves a later directory in a merged directory",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "moved")
			saveParityFile(t, db, lib, "Unforged/moved/a", "")
			recordParityCopies(t, db, media, parityCopy{"a.1/f", "N1"}, parityCopy{"a.1/f.1/x", "N2"}, parityCopy{"a/f/y", "N3"})
			return selection{mediaID: &media.ID}
		},
		// a.1 and a.1/f.1; Media directory a/f meets the File f and joins f.1.
		want: [5]int64{3, 2, 0, 0, 0},
	}, {
		name: "a numbered File moves a later directory onto an existing one",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "onto")
			saveParityFile(t, db, lib, "Unforged/onto/p/G", "")
			_, err := lib.MkdirAll(context.Background(), Root.ID, "Unforged/onto/p/G.1.1", 0o755)
			require.NoError(t, err)
			recordParityCopies(t, db, media, parityCopy{"p/G", "N1"}, parityCopy{"p/G.1/z", "N2"})
			return selection{mediaID: &media.ID}
		},
		// The new File G becomes G.1, so Media directory G.1 resolves to the existing G.1.1.
		want: [5]int64{2, 0, 0, 0, 0},
	}, {
		name: "collisions resolved across a batch boundary",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "batches")
			_, err := lib.MkdirAll(context.Background(), Root.ID, "Unforged/batches/keep", 0o755)
			require.NoError(t, err)
			saveParityFile(t, db, lib, "Unforged/batches/keep/same.txt", "SAME")
			saveParityFile(t, db, lib, "Unforged/batches/keep/diff.txt", "OLD")
			saveParityFile(t, db, lib, "Unforged/batches/blocked", "")
			saveParityFile(t, db, lib, "Unforged/batches/m", "")
			// The first batch ends with m.1/node; the second one meets what the first created.
			copies := []parityCopy{{"blocked/b.txt", "B"}, {"keep/diff.txt", "NEW"}, {"keep/new.txt", "N1"},
				{"keep/same.txt", "SAME"}, {"m.1/clash", "C1"}, {"m.1/early.txt", "E"}}
			for index := 0; index < archiveImportBatchSize-7; index++ {
				copies = append(copies, parityCopy{fmt.Sprintf("m.1/fill%06d", index), fmt.Sprintf("F%d", index)})
			}
			copies = append(copies, parityCopy{"m.1/node", "NODE"}, parityCopy{"m/clash", "C2"},
				parityCopy{"m/node/x", "X"}, parityCopy{"n/dup", "E"})
			recordParityCopies(t, db, media, copies...)
			return selection{mediaID: &media.ID}
		},
		// blocked.1 beside the File blocked, keep joined with diff.txt numbered, m.1 joined by m with
		// clash.1 and node.1; same.txt and n/dup are existing.
		want: [5]int64{archiveImportBatchSize + 1, 3, 0, 2, 0},
	}, {
		name: "Media of one identity share their directories",
		prepare: func(t *testing.T, db *gorm.DB, lib *Library) selection {
			volume := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "SHARED")
			disc := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_DISC, "SHARED")
			_, err := lib.MkdirAll(context.Background(), Root.ID, "Unforged/SHARED/v/f.1", 0o755)
			require.NoError(t, err)
			v := recordParityCopies(t, db, volume, parityCopy{"v/f", "N1"})
			d := recordParityCopies(t, db, disc, parityCopy{"v/f/g", "N2"})
			return selection{ids: []int64{d["v/"], v["v/"]}}
		},
		// The Volume's File f comes first, so the Disc's directory f resolves to the existing f.1.
		want: [5]int64{2, 0, 0, 0, 0},
	}}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db, lib := newTestLibrary(t)
			selected := test.prepare(t, db, lib)
			nodes := func() (directories, regular int64) {
				require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_DIRECTORY).Count(&directories).Error)
				require.NoError(t, db.Model(ModelFile).Where("kind = ?", entity.FileKind_FILE_KIND_REGULAR).Count(&regular).Error)
				return directories, regular
			}

			// The report changes nothing and announces exactly what the admission then creates.
			directories, regular := nodes()
			report, err := lib.ImportArchivePositionSelection(ctx, selected.ids, selected.mediaID, true)
			require.NoError(t, err)
			reportedDirectories, reportedRegular := nodes()
			require.Equal(t, [2]int64{directories, regular}, [2]int64{reportedDirectories, reportedRegular})
			applied, err := lib.ImportArchivePositionSelection(ctx, selected.ids, selected.mediaID, false)
			require.NoError(t, err)
			require.Equal(t, test.want, archiveImportCounts(applied))
			require.Equal(t, test.want, archiveImportCounts(report))
			appliedDirectories, appliedRegular := nodes()
			require.Equal(t, applied.Directories, appliedDirectories-directories)
			require.Equal(t, applied.Files, appliedRegular-regular)

			// Afterwards both report every signed copy as existing.
			again, err := lib.ImportArchivePositionSelection(ctx, selected.ids, selected.mediaID, true)
			require.NoError(t, err)
			repeated, err := lib.ImportArchivePositionSelection(ctx, selected.ids, selected.mediaID, false)
			require.NoError(t, err)
			require.Equal(t, archiveImportCounts(repeated), archiveImportCounts(again))
			require.Zero(t, repeated.Files+repeated.Directories)
			require.Equal(t, test.want[0]+test.want[3], repeated.ExistingFiles)
		})
	}
}

func TestImportArchivePositionSelectionReportsBesideAWriteTransaction(t *testing.T) {
	// A report reads the Catalog's reader pool, so a held write transaction does not delay it.
	catalog, err := resource.OpenCatalog("sqlite", filepath.Join(t.TempDir(), "catalog.db"), func(*gorm.DB) error { return nil })
	require.NoError(t, err)
	defer func() { require.NoError(t, catalog.Close()) }()
	lib := NewWithCatalog(catalog.Write, catalog.Read, nil)
	require.NoError(t, lib.AutoMigrate())
	media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "beside")
	recordParityCopies(t, catalog.Write, media, parityCopy{"dir/a.txt", "A"}, parityCopy{"dir/b.txt", "B"})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx := catalog.Write.WithContext(ctx).Begin()
	require.NoError(t, tx.Error)
	defer func() { _ = tx.Rollback().Error }()
	require.NoError(t, tx.Create(&fileRow{Name: "pending", Kind: entity.FileKind_FILE_KIND_DIRECTORY}).Error)
	report, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, true)
	require.NoError(t, err)
	require.Equal(t, [5]int64{2, 3, 0, 0, 0}, archiveImportCounts(report))
}

func TestImportArchivePositionSelectionConvergesWithConcurrentWriters(t *testing.T) {
	// An admission and Archive allocations share Unforged/Archive/set, and two Media of one identity
	// share Unforged/SHARED/set; every writer requests the same names.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	const count = 300
	record := func(kind entity.MediaKind, identity, content string) *Media {
		media := createParityMedia(t, lib, kind, identity)
		copies := make([]parityCopy, 0, count)
		for index := 0; index < count; index++ {
			copies = append(copies, parityCopy{fmt.Sprintf("set/%04d.txt", index), fmt.Sprintf("%s-%d", content, index)})
		}
		recordParityCopies(t, db, media, copies...)
		return media
	}
	archive := record(entity.MediaKind_MEDIA_KIND_VOLUME, "Archive", "archive")
	volume := record(entity.MediaKind_MEDIA_KIND_VOLUME, "SHARED", "volume")
	disc := record(entity.MediaKind_MEDIA_KIND_DISC, "SHARED", "disc")

	start := make(chan struct{})
	errs := make(chan error, 4)
	admit := func(media *Media) {
		<-start
		result, err := lib.ImportArchivePositionSelection(ctx, nil, &media.ID, false)
		if err == nil && result.Files != count {
			err = fmt.Errorf("Media %s admitted %d Files", media.Identity, result.Files)
		}
		errs <- err
	}
	go admit(archive)
	go admit(volume)
	go admit(disc)
	go func() {
		<-start
		for index := 0; index < count; index++ {
			if _, err := lib.CreateArchiveFile(ctx, fmt.Sprintf("set/%04d.txt", index)); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	close(start)
	for range 4 {
		require.NoError(t, <-errs)
	}

	// Each requested name ends once as itself and once numbered in each shared directory.
	for _, directory := range []string{"Unforged/Archive/set", "Unforged/SHARED/set"} {
		parent, err := lib.GetByPath(ctx, Root.ID, directory)
		require.NoError(t, err)
		require.NotNil(t, parent)
		var names []string
		require.NoError(t, db.Model(ModelFile).Where("parent_id = ?", parent.ID).Pluck("name", &names).Error)
		want := make([]string, 0, 2*count)
		for index := 0; index < count; index++ {
			want = append(want, fmt.Sprintf("%04d.txt", index), fmt.Sprintf("%04d.1.txt", index))
		}
		require.ElementsMatch(t, want, names, directory)
	}
}
