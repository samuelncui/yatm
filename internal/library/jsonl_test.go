package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestLibraryJSONLRoundTrip(t *testing.T) {
	// Isolate the export and import sides of the round trip.
	ctx := context.Background()
	source := newJSONLTestLibrary(t)
	target := newJSONLTestLibrary(t)

	// Seed more than one batch across every exported entity type.
	hash := []byte("01234567890123456789012345678901")
	files := make([]*File, 0, batchSize+1)
	for index := 1; index <= batchSize+1; index++ {
		files = append(files, &File{
			ID: int64(index), Name: fmt.Sprintf("file-%03d", index), Mode: 0o644, Size: int64(index), Hash: hash,
		})
	}
	files[0].Note = "keep this note"
	trash := &File{
		ID: TrashFileID, Name: ".Trash", Kind: entity.FileKind_FILE_KIND_DIRECTORY, Note: "retained trash metadata",
	}
	files = append(files, trash)
	recordedAt := time.Unix(100, 0).UTC()
	order := make([]byte, 17)
	order[0] = 'b'
	binary.BigEndian.PutUint64(order[1:9], 7)
	createFileRows(t, source.db, files...)
	require.NoError(t, source.EditFileMetadata(ctx, []int64{1}, FileMetadataEdit{
		AddTags: []string{"archive", "favorite"},
	}))
	require.NoError(t, source.EditFileMetadata(ctx, []int64{TrashFileID}, FileMetadataEdit{
		AddTags: []string{"system"},
	}))
	require.NoError(t, source.db.Create(&Media{
		ID: 7, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC007",
		Profile: entity.NewTapeProfile(nil, ""), CreatedAtNS: recordedAt.UnixNano(),
	}).Error)
	require.NoError(t, source.db.Create(&Position{
		ID: 9, MediaID: 7, Path: "file-001", Mode: 0o644, Size: 1, Signature: positionSignature(t, hash, 1), WrittenAtNS: recordedAt.UnixNano(),

		StorageMetadata: (&entity.LtfsMetadata{Extents: []*entity.LtfsExtent{{
			Partition: "b", StartBlock: 7, ByteCount: 1,
		}}}).Pack(),
	}).Error)
	require.NoError(t, source.db.Create(&Position{
		ID: 10, MediaID: 7, Path: "directory/", IsDir: true,
	}).Error)
	require.NoError(t, source.db.Create(&Position{
		ID: 11, MediaID: 7, Path: "directory/file-002", Mode: 0o644, Size: 2, StoredSize: proto.Int64(1),
		StorageMetadata: &entity.StorageMetadata{Compression: "zstd", StoredSignature: positionSignature(t, hash, 1)},
		WrittenAtNS:     recordedAt.UnixNano(),
	}).Error)

	// Stream the snapshot and verify its stable framing and entity order.
	var snapshot bytes.Buffer
	require.NoError(t, source.Export(ctx, &snapshot, []entity.LibraryEntityType{
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE,
	}))
	lines := bytes.Split(bytes.TrimSpace(snapshot.Bytes()), []byte("\n"))
	header := new(jsonlInputRecord)
	require.NoError(t, json.Unmarshal(lines[0], header))
	require.Equal(t, "yatm-library-backup", header.Format)
	require.Equal(t, jsonlFormatVersion, header.Version)
	require.Equal(t, []string{recordTypeSeries, recordTypeMedia, recordTypeParityShard, recordTypeFile, recordTypeFileVersion, recordTypeFileVersionArchive, recordTypePosition}, header.Entities)
	var headerFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(lines[0], &headerFields))
	for _, name := range []string{"settings", "preview", "job"} {
		require.NotContains(t, headerFields, name)
	}
	end := new(jsonlInputRecord)
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], end))
	require.Equal(t, recordTypeEnd, end.Type)

	// Only the Position whose copy records a stored size carries the field.
	require.Equal(t, 1, bytes.Count(snapshot.Bytes(), []byte(`"stored_size"`)))
	require.Equal(t, 1, bytes.Count(snapshot.Bytes(), []byte(`"stored_size":1,`)))

	// Import the complete stream into an empty Library.
	require.NoError(t, target.Import(ctx, bytes.NewReader(snapshot.Bytes()), false))

	// Verify every entity crossed the JSON Lines boundary with stable IDs and relationships.
	var fileCount, mediaCount, positionCount int64
	require.NoError(t, target.db.Model(ModelFile).Count(&fileCount).Error)
	require.NoError(t, target.db.Model(ModelMedia).Count(&mediaCount).Error)
	require.NoError(t, target.db.Model(ModelPosition).Count(&positionCount).Error)
	require.Equal(t, int64(batchSize+2), fileCount)
	importedFile := new(fileRow)
	require.NoError(t, target.db.First(importedFile, 1).Error)
	require.Equal(t, "keep this note", importedFile.Note)
	fileTags, err := target.MGetFileTags(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, []string{"archive", "favorite"}, fileTags[1])
	importedTrash := new(fileRow)
	require.NoError(t, target.db.Where("id = ?", TrashFileID).First(importedTrash).Error)
	require.Equal(t, "retained trash metadata", importedTrash.Note)
	require.Equal(t, TrashName, importedTrash.Name)
	trashTags, err := target.MGetFileTags(ctx, TrashFileID)
	require.NoError(t, err)
	require.Equal(t, []string{"system"}, trashTags[TrashFileID])
	require.Equal(t, int64(1), mediaCount)
	importedMedia := new(Media)
	require.NoError(t, target.db.First(importedMedia, 7).Error)
	require.NotNil(t, importedMedia.Profile.GetTape().GetLtfs())
	require.Equal(t, int64(3), positionCount)

	position := new(Position)
	require.NoError(t, target.db.First(position, 9).Error)
	require.False(t, target.db.Migrator().HasColumn(&Position{}, "file_id"))
	require.Equal(t, int64(7), position.MediaID)
	require.Equal(t, "file-001", position.Path)
	require.Equal(t, hash, contentHash(position.Signature))
	require.Equal(t, order, position.StorageOrder())
	require.Equal(t, uint64(7), position.StorageMetadata.GetLtfs().Extents[0].StartBlock)
	require.Nil(t, position.StoredSize)
	stored := new(Position)
	require.NoError(t, target.db.First(stored, 11).Error)
	require.Equal(t, proto.Int64(1), stored.StoredSize)
	require.True(t, proto.Equal(&entity.StorageMetadata{Compression: "zstd", StoredSignature: positionSignature(t, hash, 1)}, stored.StorageMetadata), "the stored signature crosses the export")
	directory := new(Position)
	require.NoError(t, target.db.Where("path = ?", "directory/").First(directory).Error)
	require.True(t, directory.IsDir)
	require.Empty(t, directory.StorageOrder())
}

func TestLibraryRejectsPreviousDraftFormatsWithoutMutation(t *testing.T) {
	for _, version := range []int{1, 2, 3, 4, 5} {
		lib := newJSONLTestLibrary(t)
		createFileRows(t, lib.db, &File{ID: 7, Name: "kept"})
		snapshot := fmt.Sprintf("{\"type\":\"header\",\"format\":\"yatm-library\",\"version\":%d,\"entities\":[\"file\"]}\n{\"type\":\"end\"}\n", version)
		require.ErrorContains(t, lib.Import(context.Background(), strings.NewReader(snapshot), false), "invalid Library header")
		kept, err := lib.GetFile(context.Background(), 7)
		require.NoError(t, err)
		require.Equal(t, "kept", kept.Name)
	}
}

func TestLibraryJSONLRejectsNonV1Versions(t *testing.T) {
	for _, version := range []int{2, 3} {
		lib := newJSONLTestLibrary(t)
		createFileRows(t, lib.db, &File{ID: 7, Name: "kept"})
		snapshot := fmt.Sprintf("{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":%d,\"entities\":[\"file\"]}\n{\"type\":\"end\"}\n", version)

		err := lib.Import(context.Background(), strings.NewReader(snapshot), false)
		require.ErrorContains(t, err, fmt.Sprintf("unsupported Library backup version %d", version))
		kept, err := lib.GetFile(context.Background(), 7)
		require.NoError(t, err)
		require.Equal(t, "kept", kept.Name)
	}
}

func TestLibraryJSONLImportPreservesSettings(t *testing.T) {
	// Store all three groups before replacing the selected Library metadata.
	ctx := context.Background()
	target := newJSONLTestLibrary(t)
	module := settingspkg.New(target.db, settingspkg.PreviewDefinition{Default: func() (*entity.PreviewSettings, error) {
		return &entity.PreviewSettings{}, nil
	}})
	require.NoError(t, module.AutoMigrate())
	librarySettings := &entity.LibrarySettings{IncludeFilesWithoutVersions: false}
	generalSettings := &entity.GeneralSettings{ConfirmRemove: false}
	previewSettings := &entity.PreviewSettings{Enabled: true, Concurrency: 7}
	jobSettings := &entity.JobSettings{Execution: settingspkg.DefaultJobExecution()}
	_, err := module.Library.Save(ctx, librarySettings)
	require.NoError(t, err)
	_, err = module.General.Save(ctx, generalSettings)
	require.NoError(t, err)
	_, err = module.Preview.Save(ctx, previewSettings)
	require.NoError(t, err)
	_, err = module.Job.Save(ctx, jobSettings)
	require.NoError(t, err)

	// Import a valid empty File snapshot, which must not enter the Settings boundary.
	snapshot := strings.NewReader(
		"{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"entities\":[\"file\",\"file_version\",\"file_version_archive\"]}\n" +
			"{\"type\":\"end\"}\n",
	)
	require.NoError(t, target.Import(ctx, snapshot, false))

	// Every group remains byte-for-byte equivalent to the operator's value.
	afterLibrary, err := module.Library.Current(ctx)
	require.NoError(t, err)
	afterGeneral, err := module.General.Current(ctx)
	require.NoError(t, err)
	afterPreview, err := module.Preview.Current(ctx)
	require.NoError(t, err)
	afterJob, err := module.Job.Current(ctx)
	require.NoError(t, err)
	require.True(t, proto.Equal(librarySettings, afterLibrary))
	require.True(t, proto.Equal(generalSettings, afterGeneral))
	require.True(t, proto.Equal(previewSettings, afterPreview))
	require.True(t, proto.Equal(jobSettings, afterJob))
}

func TestLibraryJSONLImportRollsBackTruncatedSnapshot(t *testing.T) {
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)

	// Preserve an existing row that would be deleted before the truncated stream is detected.
	createFileRows(t, lib.db, &File{ID: 1, Name: "existing", Mode: 0o644})
	snapshot := bytes.NewBufferString(
		"{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"entities\":[\"file\"]}\n" +
			"{\"type\":\"file\",\"data\":{\"id\":2,\"name\":\"replacement\",\"kind\":1,\"updated_at_ns\":\"0\"}}\n",
	)

	// Reject the missing end marker and roll back the preceding delete and insert.
	err := lib.Import(ctx, snapshot, false)
	require.ErrorContains(t, err, "missing Library end record")

	files := make([]*fileRow, 0, 1)
	require.NoError(t, lib.db.Order("id ASC").Find(&files).Error)
	require.Len(t, files, 1)
	require.Equal(t, int64(1), files[0].ID)
	require.Equal(t, "existing", files[0].Name)
}

func TestLibraryJSONLImportClearsOnlyDeclaredEntities(t *testing.T) {
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)

	// Seed two entity types, then import an explicitly empty File snapshot.
	createFileRows(t, lib.db, &File{ID: 1, Name: "file", Mode: 0o644})
	require.NoError(t, lib.db.Create(&Media{
		ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001",
		Profile: entity.NewTapeProfile(nil, ""),
	}).Error)
	snapshot := bytes.NewBufferString(
		"{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"entities\":[\"file\"]}\n" +
			"{\"type\":\"end\"}\n",
	)
	require.NoError(t, lib.Import(ctx, snapshot, false))

	// The header distinguishes an empty selected table from an entity absent from the snapshot.
	var fileCount, mediaCount int64
	require.NoError(t, lib.db.Model(ModelFile).Count(&fileCount).Error)
	require.NoError(t, lib.db.Model(ModelMedia).Count(&mediaCount).Error)
	require.Zero(t, fileCount)
	require.Equal(t, int64(1), mediaCount)
}

func TestLibraryImportsLegacyJSONBackupAndReindexesPositions(t *testing.T) {
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	recordedAt := time.Unix(100, 0).UTC()
	createFileRows(t, lib.db, &File{ID: 99, Name: "replaced", Mode: 0o644})

	// legacy exported one JSON object containing whole-table arrays and no Position parent index.
	backup, err := json.Marshal(map[string]any{
		"files": []*legacyLibraryFile{{ID: 1, Name: "file.txt", Mode: 0o644, Size: 7}},
		"tapes": []*legacyLibraryTape{{ID: 2, Barcode: "ABC002", CreateTime: recordedAt}},
		"positions": []*legacyLibraryPosition{
			{ID: 3, FileID: 1, TapeID: 2, Path: "directory/file.txt", Mode: 0o644, Size: 7},
			{ID: 4, FileID: 1, TapeID: 2, Path: "root-copy.txt", Mode: 0o644, Size: 7},
		},
	})
	require.NoError(t, err)
	require.NoError(t, lib.Import(ctx, bytes.NewReader(backup), false))

	// Import preserves legacy identities and materializes directly queryable directory rows.
	var files []*fileRow
	require.NoError(t, lib.db.Order("id").Find(&files).Error)
	require.Len(t, files, 1)
	require.Equal(t, int64(1), files[0].ID)
	root, _, err := lib.ListPositionsPage(ctx, 2, "", "", 1000)
	require.NoError(t, err)
	require.Len(t, root, 2)
	require.Equal(t, "directory/", root[0].Path)
	require.True(t, root[0].IsDir)
	require.Zero(t, root[0].Size)
	require.Equal(t, "root-copy.txt", root[1].Path)
	children, _, err := lib.ListPositionsPage(ctx, 2, "directory/", "", 1000)
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, int64(3), children[0].ID)
	require.Equal(t, "directory/file.txt", children[0].Path)
	media := new(Media)
	require.NoError(t, lib.db.First(media, 2).Error)
	require.NotNil(t, media.Profile.GetTape().GetLtfs())
}

func TestLibraryLegacyImportConvertsDirectoryModeAtTheBoundary(t *testing.T) {
	// legacy has no Kind field; directories and Trash are represented by their legacy mode.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	backup, err := json.Marshal(map[string]any{"files": []*legacyLibraryFile{
		{ID: TrashFileID, Name: ".Trash", Mode: uint32(fs.ModeDir | 0o755)},
		{ID: 9, Name: "documents", Mode: uint32(fs.ModeDir | 0o700)},
		{ID: 10, ParentID: 9, Name: "document.txt", Mode: 0o644},
	}})
	require.NoError(t, err)
	require.NoError(t, lib.Import(ctx, bytes.NewReader(backup), false))

	// The current catalog persists explicit types and keeps the original hierarchy.
	files, err := lib.ReadFileRows(ctx, []int64{TrashFileID, 9, 10})
	require.NoError(t, err)
	require.Equal(t, entity.FileKind_FILE_KIND_DIRECTORY, files[TrashFileID].Kind)
	require.Equal(t, TrashName, files[TrashFileID].Name)
	require.Equal(t, entity.FileKind_FILE_KIND_DIRECTORY, files[9].Kind)
	require.Equal(t, entity.FileKind_FILE_KIND_REGULAR, files[10].Kind)
	require.EqualValues(t, 9, files[10].ParentID)
	child, err := lib.MkdirAll(ctx, 9, "nested", 0o755)
	require.NoError(t, err)
	require.Equal(t, entity.FileKind_FILE_KIND_DIRECTORY, child.Kind)
}

func TestLibraryLegacyJSONImportValidatesBeforeReplacingData(t *testing.T) {
	// Preserve an existing row behind a syntactically invalid replacement.
	ctx := context.Background()
	lib := newJSONLTestLibrary(t)
	createFileRows(t, lib.db, &File{ID: 1, Name: "existing.txt", Mode: 0o644})
	backup := `{"files":[{"id":2,"name":"replacement.txt","mode":420}]} {}`

	// Reject trailing JSON before the replacement transaction starts.
	err := lib.Import(ctx, strings.NewReader(backup), false)
	require.ErrorContains(t, err, "unexpected trailing data")
	files := make([]*fileRow, 0, 1)
	require.NoError(t, lib.db.Order("id").Find(&files).Error)
	require.Len(t, files, 1)
	require.Equal(t, "existing.txt", files[0].Name)
}

func TestLibraryLegacyJSONImportRollsBackInvalidPositionIndex(t *testing.T) {
	ctx := context.Background()
	_, lib := newTestLibrary(t)

	// Seed one complete Library that must survive a rejected replacement snapshot.
	recordedAt := time.Unix(100, 0).UTC()
	createFileRows(t, lib.db, &File{ID: 1, Name: "existing.txt", Mode: 0o644})
	require.NoError(t, lib.db.Create(&Media{
		ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001",
		Profile: entity.NewTapeProfile(nil, ""), CreatedAtNS: recordedAt.UnixNano(),
	}).Error)
	require.NoError(t, lib.db.Create(&Position{
		ID: 1, MediaID: 1, Path: "existing.txt",
	}).Error)

	// Import syntactically valid legacy snapshots whose Position cannot be indexed safely, or would make a
	// backup of the Library that no import accepts.
	for want, position := range map[string]*legacyLibraryPosition{
		"path": {ID: 2, FileID: 2, TapeID: 2, Path: "../replacement.txt"},
		"size": {ID: 2, FileID: 2, TapeID: 2, Path: "replacement.txt", Size: -7},
	} {
		backup, err := json.Marshal(map[string]any{
			"files":     []*legacyLibraryFile{{ID: 2, Name: "replacement.txt", Mode: 0o644}},
			"tapes":     []*legacyLibraryTape{{ID: 2, Barcode: "ABC002", CreateTime: recordedAt}},
			"positions": []*legacyLibraryPosition{position},
		})
		require.NoError(t, err)
		require.ErrorContains(t, lib.Import(ctx, bytes.NewReader(backup), false), want)
	}

	// The import transaction must restore every original entity after reindexing fails.
	var files []*fileRow
	require.NoError(t, lib.db.Order("id").Find(&files).Error)
	require.Len(t, files, 1)
	require.Equal(t, "existing.txt", files[0].Name)
	var media []*Media
	require.NoError(t, lib.db.Order("id").Find(&media).Error)
	require.Len(t, media, 1)
	require.Equal(t, "ABC001", media[0].Identity)
	positions, _, err := lib.ListPositionsPage(ctx, 1, "", "", 1000)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, "existing.txt", positions[0].Path)
}

func TestLibraryAutoMigrateRejectsLegacyPositionSchema(t *testing.T) {
	db := openTestLibraryDB(t)
	require.NoError(t, db.Exec("CREATE TABLE positions (id INTEGER PRIMARY KEY, tape_id INTEGER, path TEXT)").Error)

	err := New(db).AutoMigrate()
	require.ErrorContains(t, err, "yatm-migrate")
}

func TestLibraryJSONLImportRejectsInvalidSnapshots(t *testing.T) {
	tests := []struct {
		name     string
		snapshot string
		want     string
	}{
		{name: "empty", want: "detect library import failed"},
		{name: "malformed header", snapshot: "{\n", want: "detect library import failed"},
		{
			name: "unknown tracking evidence",
			snapshot: `{"type":"header","format":"yatm-library-backup","version":1,"entities":["file","file_version","file_version_archive","location","file_location","file_tracking_key"]}
{"type":"file","data":{"id":2,"name":"replacement","kind":1,"updated_at_ns":"0"}}
{"type":"file_tracking_key","data":{"file_id":2,"kind":"yatm_uuid","scope":"test","key_value":"a2V5"}}
{"type":"end"}
`,
			want: "unsupported tracking evidence",
		},
		{
			name:     "wrong header type",
			snapshot: "{\"type\":\"file\",\"format\":\"yatm-library-backup\",\"version\":1}\n",
			want:     "invalid Library header",
		},
		{
			name:     "wrong format",
			snapshot: "{\"type\":\"header\",\"format\":\"other\",\"version\":1}\n",
			want:     "invalid Library header",
		},
		{
			name:     "wrong version",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":999}\n",
			want:     "unsupported Library backup version",
		},
		{
			name:     "Settings field",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"settings\":{}}\n",
			want:     "unknown field",
		},
		{
			name: "unknown entity",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"unknown\"]}\n",
			want: "unknown Library entity",
		},
		{
			name: "duplicate entity",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"file\",\"file\"]}\n",
			want: "duplicate Library entity",
		},
		{
			name: "undeclared record",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1}\n" +
				"{\"type\":\"file\",\"data\":{\"id\":2}}\n{\"type\":\"end\"}\n",
			want: "undeclared Library record type",
		},
		{
			name: "invalid record",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"file\"]}\n" +
				"{\"type\":\"file\",\"data\":{\"id\":\"invalid\"}}\n{\"type\":\"end\"}\n",
			want: "cannot unmarshal",
		},
		{
			name: "invalid File metadata",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"file\"]}\n" +
				"{\"type\":\"file\",\"data\":{\"id\":2,\"name\":\"bad\",\"kind\":1,\"updated_at_ns\":\"0\",\"tags\":[\"\"]}}\n{\"type\":\"end\"}\n",
			want: "Tag must not be empty",
		},
		{
			name: "duplicate record",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"file\"]}\n" +
				"{\"type\":\"file\",\"data\":{\"id\":2,\"name\":\"a\",\"kind\":1,\"updated_at_ns\":\"0\"}}\n" +
				"{\"type\":\"file\",\"data\":{\"id\":2,\"name\":\"b\",\"kind\":1,\"updated_at_ns\":\"0\"}}\n{\"type\":\"end\"}\n",
			want: "insert library file records failed",
		},
		{
			name: "two Locations of one root",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1," +
				"\"entities\":[\"file\",\"file_version\",\"file_version_archive\",\"location\",\"file_location\",\"file_tracking_key\"]}\n" +
				"{\"type\":\"location\",\"data\":{\"id\":1,\"name\":\"a\",\"executor_id\":\"local\",\"root_path\":\"/data\",\"config\":{},\"created_at_ns\":\"0\"}}\n" +
				"{\"type\":\"location\",\"data\":{\"id\":2,\"name\":\"b\",\"executor_id\":\"local\",\"root_path\":\"/data\",\"config\":{},\"created_at_ns\":\"0\"}}\n" +
				"{\"type\":\"end\"}\n",
			want: "another Location has this root path",
		},
		{
			name: "trailing record",
			snapshot: "{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1}\n" +
				"{\"type\":\"end\"}\n{\"type\":\"end\"}\n",
			want: "unexpected data after library end record",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Seed data whose preservation proves all post-header failures roll back.
			lib := newJSONLTestLibrary(t)
			createFileRows(t, lib.db, &File{ID: 1, Name: "existing", Mode: 0o644})
			require.NoError(t, lib.db.Create(&FileTag{FileID: 1, Tag: "existing"}).Error)

			// Reject the malformed snapshot at its semantic boundary.
			err := lib.Import(context.Background(), strings.NewReader(test.snapshot), false)
			require.ErrorContains(t, err, test.want)

			// Keep the original Library unchanged after every rejected import.
			files := make([]*fileRow, 0, 1)
			require.NoError(t, lib.db.Order("id ASC").Find(&files).Error)
			require.Len(t, files, 1)
			require.Equal(t, int64(1), files[0].ID)
			require.Equal(t, "existing", files[0].Name)
			var tagCount int64
			require.NoError(t, lib.db.Model(ModelFileTag).Where("file_id = ?", 1).Count(&tagCount).Error)
			require.Equal(t, int64(1), tagCount)
		})
	}
}

func TestLibraryJSONLImportBoundsRecordSize(t *testing.T) {
	lib := newJSONLTestLibrary(t)

	// Place an oversized second record after a valid header to enter the transactional path.
	snapshot := strings.NewReader(
		"{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"entities\":[\"file\"]}\n" +
			strings.Repeat("x", maxJSONLRecordSize+1) + "\n",
	)

	// Bound malformed input independently of the total snapshot size.
	err := lib.Import(context.Background(), snapshot, false)
	require.ErrorContains(t, err, "token too long")
}

func TestLibraryJSONLImportInsertsWholeAndPartialBatches(t *testing.T) {
	// More Files than two batches, the last one partial, with Tags on every third, come back as they were exported.
	ctx := context.Background()
	kinds := []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE}
	source := newJSONLTestLibrary(t)
	var files []*fileRow
	var tags []*FileTag
	for index := range 2*importBatchSize + 7 {
		files = append(files, &fileRow{ID: int64(index + 1), Name: fmt.Sprintf("file%05d", index), Kind: entity.FileKind_FILE_KIND_REGULAR, UpdatedAtNS: int64(index)})
		if index%3 == 0 {
			tags = append(tags, &FileTag{FileID: int64(index + 1), Tag: "kept"})
		}
	}
	require.NoError(t, source.db.CreateInBatches(files, 100).Error)
	require.NoError(t, source.db.CreateInBatches(tags, 100).Error)
	var exported, again bytes.Buffer
	require.NoError(t, source.Export(ctx, &exported, kinds))
	target := newJSONLTestLibrary(t)
	require.NoError(t, target.Import(ctx, bytes.NewReader(exported.Bytes()), false))
	require.NoError(t, target.Export(ctx, &again, kinds))
	require.Equal(t, exported.String(), again.String())

	// A row that YATM refuses is named, although others wait to be inserted with it.
	invalid := bytes.Replace(exported.Bytes(), []byte(`"file00300"`), []byte(`"file/0300"`), 1)
	require.ErrorContains(t, target.Import(ctx, bytes.NewReader(invalid), false), "import record 302: invalid File name")

	// A row that the database refuses fails the import with the range of its batch, and nothing changes.
	lines := bytes.Split(exported.Bytes(), []byte("\n"))
	lines[len(lines)-3] = lines[len(lines)-4]
	require.ErrorContains(t, target.Import(ctx, bytes.NewReader(bytes.Join(lines, []byte("\n"))), false),
		fmt.Sprintf("import records %d to %d", 2+2*importBatchSize, 1+len(files)))
	again.Reset()
	require.NoError(t, target.Export(ctx, &again, kinds))
	require.Equal(t, exported.String(), again.String())
}

func TestLibraryJSONLImportChecksTheFileTree(t *testing.T) {
	// chain is a directory with File ID 1, a directory in it and so on, and a regular File with that many ancestors.
	chain := func(ancestors int) []*fileRow {
		var rows []*fileRow
		for depth := range ancestors {
			rows = append(rows, &fileRow{ID: int64(depth + 1), ParentID: int64(depth), Name: "directory", Kind: entity.FileKind_FILE_KIND_DIRECTORY})
		}
		return append(rows, &fileRow{ID: int64(ancestors + 1), ParentID: int64(ancestors), Name: "file", Kind: entity.FileKind_FILE_KIND_REGULAR})
	}
	directory := func(id, parentID int64) *fileRow {
		return &fileRow{ID: id, ParentID: parentID, Name: fmt.Sprint(id), Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	}
	for _, test := range []struct {
		name  string
		files []*fileRow
		valid bool
	}{
		{"as deep as allowed", chain(maxFilePathDepth), true},
		{"too deep", chain(maxFilePathDepth + 1), false},
		{"in the Trash", []*fileRow{directory(TrashFileID, 0), directory(5, TrashFileID)}, true},
		{"parent that follows its child", []*fileRow{directory(5, 9), directory(9, 0)}, true},
		{"missing parent", []*fileRow{directory(5, 9)}, false},
		{"regular parent", append(chain(0), directory(5, 1)), false},
		{"own parent", []*fileRow{directory(5, 5)}, false},
		{"cycle", []*fileRow{directory(1, 0), directory(5, 6), directory(6, 5)}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			lib := newJSONLTestLibrary(t)
			require.NoError(t, lib.db.Where("1 = 1").Delete(ModelFile).Error)
			require.NoError(t, lib.db.Create(test.files).Error)
			err := validateImportedTree(ctx, lib.db)
			if test.valid {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestLibraryJSONLExportPropagatesWriterFailure(t *testing.T) {
	lib := newJSONLTestLibrary(t)
	require.NoError(t, lib.db.Create(&Media{
		ID: 1, Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC001",
		Profile: entity.NewTapeProfile(nil, ""),
	}).Error)

	// Allow the header write and fail while emitting the first selected row.
	writerErr := errors.New("writer failed")
	writer := &failAfterWriter{remainingWrites: 1, err: writerErr}
	err := lib.Export(context.Background(), writer, []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA})
	require.ErrorIs(t, err, writerErr)
	require.ErrorContains(t, err, "encode library media record failed")
}

func newJSONLTestLibrary(t *testing.T) *Library {
	t.Helper()
	_, lib := newTestLibrary(t)
	return lib
}

type failAfterWriter struct {
	remainingWrites int
	err             error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.remainingWrites == 0 {
		return 0, w.err
	}
	w.remainingWrites--
	return len(p), nil
}

func positionSignature(t *testing.T, hash []byte, size int64) []byte {
	t.Helper()
	signature, err := entity.NewFileSignature(hash, size)
	require.NoError(t, err)
	return signature
}
