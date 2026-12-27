package library

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

const (
	JSONLContentType             = "application/x-ndjson"
	jsonlFormat                  = "yatm-library-backup"
	jsonlFormatVersion           = 1
	maxJSONLRecordSize           = 1 << 20
	recordTypeHeader             = "header"
	recordTypeMedia              = "media"
	recordTypeLegacyTape         = "tape"
	recordTypeFile               = "file"
	recordTypePosition           = "position"
	recordTypeEnd                = "end"
	recordTypeLocation           = "location"
	recordTypeFileLocation       = "file_location"
	recordTypeFileVersion        = "file_version"
	recordTypeFileVersionArchive = "file_version_archive"
	recordTypeTracking           = "file_tracking_key"
	recordTypeSeries             = "media_series"
	recordTypeParityShard        = "parity_shard"
)

type jsonlOutputRecord struct {
	Type     string   `json:"type"`
	Format   string   `json:"format,omitempty"`
	Version  int      `json:"version,omitempty"`
	Entities []string `json:"entities,omitempty"`
	Data     any      `json:"data,omitempty"`
}
type jsonlInputRecord struct {
	Type     string          `json:"type"`
	Format   string          `json:"format,omitempty"`
	Version  int             `json:"version,omitempty"`
	Entities []string        `json:"entities,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}
type libraryImportFormat uint8

const (
	libraryImportJSONL libraryImportFormat = iota + 1
	libraryImportLegacyJSON
)

// PositionRecord returns the line, without its end, that a Position has in a Library JSONL backup. The
// file list of a parity shard holds the same lines.
func PositionRecord(position *Position) ([]byte, error) {
	line, err := json.Marshal(jsonlOutputRecord{Type: recordTypePosition, Data: position})
	if err != nil {
		return nil, fmt.Errorf("encode library position record failed, id=%d, %w", position.ID, err)
	}
	return line, nil
}

// Export reads every selected entity from one consistent metadata snapshot.
func (l *Library) Export(ctx context.Context, w io.Writer, types []entity.LibraryEntityType) error {
	records, err := exportRecords(types)
	if err != nil {
		return err
	}
	return l.exportSnapshot(ctx, w, records)
}

// ExportBackup reads a complete Library backup, every record type, from one consistent metadata snapshot.
func (l *Library) ExportBackup(ctx context.Context, w io.Writer) error {
	return l.exportSnapshot(ctx, w, catalogRecordOrder)
}

// exportRecords returns the record types of the requested entity groups, in their stable order.
func exportRecords(types []entity.LibraryEntityType) ([]string, error) {
	// Expand requested entity groups to their dependent saved-content and provenance records.
	selected := map[string]struct{}{}
	for _, kind := range types {
		switch kind {
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA:
			selected[recordTypeMedia], selected[recordTypeSeries] = struct{}{}, struct{}{}
			selected[recordTypeParityShard] = struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION:
			selected[recordTypePosition] = struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE:
			selected[recordTypeFile], selected[recordTypeFileVersion] = struct{}{}, struct{}{}
			selected[recordTypeFileVersionArchive] = struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION:
			selected[recordTypeLocation] = struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION:
			selected[recordTypeFileLocation], selected[recordTypeTracking] = struct{}{}, struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_VERSION:
			selected[recordTypeFileVersion] = struct{}{}
			selected[recordTypeFileVersionArchive] = struct{}{}
		case entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_TRACKING_KEY:
			selected[recordTypeTracking] = struct{}{}
		default:
			return nil, fmt.Errorf("unsupported export entity %s", kind)
		}
	}

	names := []string{}
	for _, name := range catalogRecordOrder {
		if _, ok := selected[name]; ok {
			names = append(names, name)
		}
	}
	return names, nil
}

func (l *Library) exportSnapshot(ctx context.Context, w io.Writer, names []string) error {
	return l.readDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return (&Library{db: tx}).writeSnapshot(ctx, w, names)
	}, resource.Snapshot)
}

func (l *Library) writeSnapshot(ctx context.Context, w io.Writer, names []string) error {
	// Validate the complete snapshot before writing its header.
	header := &jsonlInputRecord{Type: recordTypeHeader, Format: jsonlFormat, Version: jsonlFormatVersion, Entities: names}
	if _, err := validateJSONLHeader(header); err != nil {
		return err
	}

	// Stream bounded entity pages from the transaction's consistent metadata view.
	encoder := json.NewEncoder(w)
	if err := encoder.Encode(header); err != nil {
		return err
	}
	for _, name := range names {
		var err error
		switch name {
		case recordTypeFile:
			err = l.exportJSONLFiles(ctx, encoder)
		case recordTypeMedia:
			err = exportJSONLRows(ctx, l.db, encoder, name, func(v *Media) int64 { return v.ID })
		case recordTypeSeries:
			err = exportJSONLRows(ctx, l.db, encoder, name, func(v *MediaSeries) int64 { return v.ID })
		case recordTypeParityShard:
			err = exportJSONLRows(ctx, l.db, encoder, name, func(v *ParityShard) int64 { return v.ID })
		case recordTypePosition:
			// The path of a copy says which directories are above it, so an import makes them again.
			err = exportJSONLRows(ctx, l.db.Where("is_dir = ?", false), encoder, name, func(v *Position) int64 { return v.ID })
		case recordTypeFileVersion:
			err = exportJSONLRows(ctx, l.db, encoder, name, func(v *FileVersion) int64 { return v.ID })
		case recordTypeFileVersionArchive:
			err = l.exportVersionArchives(ctx, encoder)
		case recordTypeLocation:
			err = exportJSONLRows(ctx, l.db, encoder, name, func(v *Location) int64 { return v.ID })
		case recordTypeFileLocation, recordTypeTracking:
			err = l.exportOriginalRelations(ctx, encoder, name)
		}
		if err != nil {
			return err
		}
	}
	return encoder.Encode(jsonlOutputRecord{Type: recordTypeEnd})
}

var catalogRecordOrder = []string{recordTypeSeries, recordTypeMedia, recordTypeParityShard, recordTypeFile, recordTypeFileVersion, recordTypeFileVersionArchive, recordTypePosition, recordTypeLocation, recordTypeFileLocation, recordTypeTracking}

func (l *Library) exportOriginalRelations(ctx context.Context, encoder *json.Encoder, name string) error {
	var after int64
	for {
		// A File has at most one original and one supported native tracking record.
		var ids []int64
		model := any(&FileLocation{})
		if name == recordTypeTracking {
			model = &FileTrackingKey{}
		}
		if err := l.db.WithContext(ctx).Model(model).Where("file_id > ?", after).Distinct("file_id").Order("file_id").Limit(batchSize).Pluck("file_id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		switch name {
		case recordTypeFileLocation:
			var rows []*FileLocation
			if err := l.db.WithContext(ctx).Where("file_id IN ?", ids).Order("file_id").Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if err := encoder.Encode(jsonlOutputRecord{Type: name, Data: row}); err != nil {
					return err
				}
			}
		case recordTypeTracking:
			var rows []*FileTrackingKey
			if err := l.db.WithContext(ctx).Where("file_id IN ?", ids).Order("file_id, kind").Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				if err := encoder.Encode(jsonlOutputRecord{Type: name, Data: row}); err != nil {
					return err
				}
			}
		}
		after = ids[len(ids)-1]
	}
}

// ErrImportDryRun reports a validated import that changed nothing: because the caller asked for a
// report instead of a replacement, the snapshot was replayed into a disposable staging Catalog and
// the Library was not written. Callers treat it as success, never as data loss.
var ErrImportDryRun = errors.New("library import dry run")

// Import reads released legacy JSON and the published current Library backup family, and replaces
// the selected catalog groups from one snapshot.
// A dry run validates the complete snapshot in a disposable staging Catalog without the Catalog writer.
func (l *Library) Import(ctx context.Context, input io.Reader, dryRun bool) error {
	format, reader, err := detectLibraryImport(input)
	if err != nil {
		err = usertext.With(err, "YATM cannot read this file as a Library backup. The Library did not change. Select a file that Export created.")
		return err
	}
	if format == libraryImportLegacyJSON {
		return l.importLegacyJSON(ctx, reader, dryRun)
	}
	return l.importJSONL(ctx, reader, dryRun)
}

func (l *Library) importJSONL(ctx context.Context, input io.Reader, dryRun bool) error {
	// Validate the declared entity groups before replacing catalog metadata.
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLRecordSize)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return err
		}
		return fmt.Errorf("empty Library import")
	}
	var header jsonlInputRecord
	if err := validateImportJSONText(scanner.Bytes()); err != nil {
		return err
	}
	headerDecoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
	headerDecoder.DisallowUnknownFields()
	if err := headerDecoder.Decode(&header); err != nil {
		return err
	}
	included, err := validateJSONLHeader(&header)
	if err != nil {
		return err
	}

	// Retain all-or-nothing import, including relationships derived from imported coverage.
	// A dry run replays the same work in a disposable Catalog instead of holding the writer.
	return l.replaceCatalog(ctx, included, dryRun, resource.ExclusiveTransactionOnce, func(tx *gorm.DB, owners map[int64]*Media) error {
		if err := clearImportedEntities(tx, included); err != nil {
			return err
		}
		batch := importBatch{first: 2}
		for number := 2; scanner.Scan(); number++ {
			var record jsonlInputRecord
			if err := validateImportJSONText(scanner.Bytes()); err != nil {
				return fmt.Errorf("decode Library record %d: %w", number, err)
			}
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				return fmt.Errorf("decode Library record %d: %w", number, err)
			}
			if record.Type == recordTypeEnd {
				if err := validateJSONLEnd(scanner, number); err != nil {
					return err
				}
				if err := batch.insert(tx, number); err != nil {
					return err
				}
				if err := resource.ContinueSequences(tx, sequencedTables...); err != nil {
					return err
				}
				if err := validateRetainedImportMedia(tx, owners); err != nil {
					return err
				}
				if err := validateCatalogImport(ctx, tx); err != nil {
					return err
				}
				if _, included := included[recordTypeFileLocation]; included {
					if err := originalTable.placeFiles(tx.WithContext(ctx)); err != nil {
						return err
					}
				}
				if _, included := included[recordTypePosition]; included {
					if err := validateImportedPositionStorage(ctx, tx); err != nil {
						return err
					}
					if err := positionTable.placeFiles(tx.WithContext(ctx)); err != nil {
						return err
					}
				}
				if err := reconcileCoveredVersions(tx, tx); err != nil {
					return err
				}
				return nil
			}
			if _, ok := included[record.Type]; !ok {
				return fmt.Errorf("undeclared Library record type %q", record.Type)
			}
			if err := batch.add(tx, &record); err != nil {
				return fmt.Errorf("import record %d: %w", number, err)
			}
			batch.bytes += len(scanner.Bytes())
			if number+1-batch.first == importBatchSize || batch.bytes >= importBatchBytes {
				if err := batch.insert(tx, number+1); err != nil {
					return err
				}
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		return fmt.Errorf("missing Library end record")
	})
}

func validateImportJSONText(data []byte) error {
	// encoding/json substitutes U+FFFD for bad UTF-8 and lone UTF-16 surrogate escapes.
	if !utf8.Valid(data) {
		return fmt.Errorf("Library JSON contains invalid UTF-8")
	}

	// Check only Unicode escapes; the normal JSON decoder still owns JSON syntax.
	for index := 0; index < len(data); index++ {
		if data[index] != '\\' {
			continue
		}
		index++
		if index+4 >= len(data) || data[index] != 'u' {
			continue
		}
		value, err := strconv.ParseUint(string(data[index+1:index+5]), 16, 16)
		if err != nil {
			return fmt.Errorf("invalid Library JSON Unicode escape, %w", err)
		}
		index += 4
		if value < 0xd800 || value > 0xdfff {
			continue
		}
		if value >= 0xdc00 || index+6 >= len(data) || data[index+1] != '\\' || data[index+2] != 'u' {
			return fmt.Errorf("Library JSON contains an unpaired Unicode surrogate")
		}
		low, err := strconv.ParseUint(string(data[index+3:index+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return fmt.Errorf("Library JSON contains an unpaired Unicode surrogate")
		}
		index += 6
	}
	return nil
}

// An import inserts the rows of at most importBatchSize records together, and fewer once their text reaches importBatchBytes.
const (
	importBatchSize  = 500
	importBatchBytes = 16 * maxJSONLRecordSize
)

// importBatch holds the rows of the records since first that an import has decoded and not inserted yet. A backup lists
// the records of one type after each other, so a batch is one statement or two. References are checked once all records
// are in, so the order of the types does not matter.
type importBatch struct {
	first     int
	bytes     int
	files     []*fileRow
	tags      []*FileTag
	positions []*Position
	versions  []*FileVersion
	archives  []*FileVersionArchive
	originals []*FileLocation
	tracking  []*FileTrackingKey
	shards    []*ParityShard
}

// insert writes the rows of the records before next, which begins another batch.
func (b *importBatch) insert(tx *gorm.DB, next int) error {
	// Imported zero timestamps remain zero without disabling name-validation hooks.
	zero := tx.Session(&gorm.Session{NowFunc: func() time.Time { return time.Unix(0, 0) }})
	for _, insert := range []func() error{
		func() error { return insertJSONLRows(zero, recordTypeFile, b.files) },
		func() error { return insertJSONLRows(tx, "File Tag", b.tags) },
		func() error { return insertJSONLRows(tx, recordTypePosition, b.positions) },
		func() error { return insertJSONLRows(tx, recordTypeFileVersion, b.versions) },
		func() error { return insertJSONLRows(tx, recordTypeFileVersionArchive, b.archives) },
		func() error { return insertJSONLRows(tx, recordTypeFileLocation, b.originals) },
		func() error { return insertJSONLRows(tx, recordTypeTracking, b.tracking) },
		func() error { return insertJSONLRows(tx, recordTypeParityShard, b.shards) },
	} {
		if err := insert(); err != nil {
			return fmt.Errorf("import records %d to %d: %w", b.first, next-1, err)
		}
	}
	*b = importBatch{first: next}
	return nil
}

// add decodes and checks one record. The few that own a configuration are inserted at once.
func (b *importBatch) add(tx *gorm.DB, record *jsonlInputRecord) error {
	// Resolve the declared record type; identity-owning records apply their local import rules.
	var value any
	var required []string
	switch record.Type {
	case recordTypeFile:
		file := new(File)
		if err := decodeCatalogJSON(record.Data, file, "updated_at_ns"); err != nil {
			return err
		}
		if (file.ID <= 0 && file.ID != TrashFileID) || (file.Kind != entity.FileKind_FILE_KIND_REGULAR && file.Kind != entity.FileKind_FILE_KIND_DIRECTORY) {
			return fmt.Errorf("invalid imported File identity")
		}
		return b.addFile(file)
	case recordTypeMedia:
		media := new(Media)
		if err := decodeCatalogJSON(record.Data, media, "created_at_ns"); err != nil {
			return err
		}
		if media.ID <= 0 {
			return fmt.Errorf("Media ID is required")
		}
		if err := validateMedia(media); err != nil {
			return err
		}
		return tx.Create(media).Error
	case recordTypeSeries:
		series := new(MediaSeries)
		if err := decodeCatalogJSON(record.Data, series, "created_at_ns"); err != nil {
			return err
		}
		if series.ID <= 0 {
			return fmt.Errorf("Media series ID is required")
		}
		if err := validateSeries(series); err != nil {
			return err
		}
		return tx.Create(series).Error
	case recordTypeLocation:
		source := new(Location)
		if err := decodeCatalogJSON(record.Data, source, "created_at_ns"); err != nil {
			return err
		}
		if source.ID <= 0 {
			return fmt.Errorf("Location ID is required")
		}
		if source.Config == nil {
			return fmt.Errorf("Location configuration is required")
		}
		if err := validateLocation(source); err != nil {
			return err
		}
		if err := checkLocationRoot(tx, source); err != nil {
			return err
		}
		source.Revision = 0
		// Preserve explicit zero timestamps while retaining normal Location save hooks.
		return tx.Session(&gorm.Session{NowFunc: func() time.Time { return time.Unix(0, 0) }}).Create(source).Error
	case recordTypePosition:
		value = new(Position)
		required = []string{"written_at_ns", "mtime_ns"}
	case recordTypeFileVersion:
		value = new(FileVersion)
		required = []string{"mtime_ns"}
	case recordTypeFileVersionArchive:
		value = new(FileVersionArchive)
		required = []string{"archived_at_ns"}
	case recordTypeFileLocation:
		value = new(FileLocation)
		required = []string{"mtime_ns"}
	case recordTypeTracking:
		value = new(FileTrackingKey)
	case recordTypeParityShard:
		value = new(ParityShard)
	default:
		return fmt.Errorf("unknown Library entity %q", record.Type)
	}

	// Validate dependent facts before insert and drop installation-local executable state.
	if err := decodeCatalogJSON(record.Data, value, required...); err != nil {
		return err
	}
	switch row := value.(type) {
	case *Position:
		if row.ID <= 0 || row.MediaID <= 0 {
			return fmt.Errorf("invalid Position identity")
		}
		if err := entity.ValidateRelativePath(row.Path); err != nil {
			return err
		}
		if row.Size < 0 {
			return fmt.Errorf("invalid imported Position size, path=%q size=%d", row.Path, row.Size)
		}
		row.AwaitPlace()
		if _, ok := entity.PositionHealth_name[int32(row.HealthStatus)]; !ok {
			return fmt.Errorf("invalid imported Position health")
		}
		if row.HealthDetail != nil {
			row.HealthDetail.JobId = 0
		}
		b.positions = append(b.positions, row)
	case *FileLocation:
		row.ParentID, row.Name = awaitPlace(row.FileID, row.Path)
		b.originals = append(b.originals, row)
	case *FileVersion:
		if row.ID <= 0 {
			return fmt.Errorf("FileVersion ID is required")
		}
		b.versions = append(b.versions, row)
	case *FileVersionArchive:
		b.archives = append(b.archives, row)
	case *FileTrackingKey:
		if row.Kind != TrackingNative {
			return fmt.Errorf("unsupported tracking evidence %q", row.Kind)
		}
		b.tracking = append(b.tracking, row)
	case *ParityShard:
		if row.ID <= 0 {
			return fmt.Errorf("parity shard ID is required")
		}
		if err := validateParityShard(row); err != nil {
			return err
		}
		if row.HealthDetail != nil {
			row.HealthDetail.JobId = 0
		}
		b.shards = append(b.shards, row)
	}
	// The row's own check runs here as well, so that its error names this record.
	if row, ok := value.(interface{ BeforeSave(*gorm.DB) error }); ok {
		return row.BeforeSave(tx)
	}
	return nil
}

func (b *importBatch) addFile(file *File) error {
	// Validate the annotation group before insertion.
	if err := validateFileNote(file.Note); err != nil {
		return fmt.Errorf("validate imported File %d note failed, %w", file.ID, err)
	}
	tags, err := normalizeTags(file.Tags)
	if err != nil {
		return fmt.Errorf("validate imported File %d Tags failed, %w", file.ID, err)
	}

	if file.ID == TrashFileID {
		file.Name = TrashName
	}
	row := fileRowFromFile(file)
	if err := row.checkRowName(); err != nil {
		return err
	}
	b.files = append(b.files, row)
	for _, tag := range tags {
		b.tags = append(b.tags, &FileTag{FileID: file.ID, Tag: tag})
	}
	return nil
}

func validateImportedPositionStorage(ctx context.Context, tx *gorm.DB) error {
	// Import records may precede their owners; validate only replaced Positions after all records arrive.
	var after int64
	for {
		var rows []struct {
			Position
			MediaProfile *entity.MediaProfile `gorm:"type:blob"`
		}
		if err := tx.WithContext(ctx).Model(&Position{}).
			Select("positions.id, positions.path, positions.storage_metadata, "+
				"positions.stored_size, media.profile AS media_profile").
			Joins("JOIN media ON media.id = positions.media_id").
			Where("positions.id > ?", after).Order("positions.id").Limit(batchSize).Scan(&rows).Error; err != nil {
			return fmt.Errorf("read imported Position storage failed, %w", err)
		}
		if len(rows) == 0 {
			return nil
		}

		// The completed relationship check guarantees every row has its immutable Media profile.
		for _, row := range rows {
			if err := validateStorageMetadata(
				row.MediaProfile, row.StorageMetadata, row.StoredSize,
			); err != nil {
				return fmt.Errorf("invalid imported Position storage, id=%d, %w", row.ID, err)
			}
		}
		after = rows[len(rows)-1].ID
	}
}

func decodeCatalogJSON(data []byte, value any, required ...string) error {
	// Reject obsolete names and numeric timestamp encodings instead of silently losing their units.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}

	// Required zero-valued instants must be explicit; missing keys indicate an incompatible shape.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range required {
		if raw := fields[name]; len(raw) == 0 || raw[0] != '"' {
			return fmt.Errorf("Library timestamp %q requires a decimal string; incompatible backup shape", name)
		}
	}
	return nil
}

func validateJSONLHeader(header *jsonlInputRecord) (map[string]struct{}, error) {
	// Reject unknown formats before interpreting any replacement groups.
	if header.Type != recordTypeHeader || header.Format != jsonlFormat {
		return nil, fmt.Errorf("invalid Library header")
	}
	if header.Version != jsonlFormatVersion {
		return nil, usertext.With(fmt.Errorf("unsupported Library backup version %d", header.Version), "This YATM version cannot read this Library backup. Use the YATM version that created it.")
	}

	// Each allowed entity appears at most once in the snapshot declaration.
	included := map[string]struct{}{}
	allowed := map[string]bool{}
	for _, name := range catalogRecordOrder {
		allowed[name] = true
	}
	for _, name := range header.Entities {
		if !allowed[name] {
			return nil, fmt.Errorf("unknown Library entity %q", name)
		}
		if _, found := included[name]; found {
			return nil, fmt.Errorf("duplicate Library entity %q", name)
		}
		included[name] = struct{}{}
	}

	// Dependent records must be replaced together with their identity-owning groups.
	_, files := included[recordTypeFile]
	_, versions := included[recordTypeFileVersion]
	if versions && !files {
		return nil, fmt.Errorf("FileVersion import requires the File group")
	}
	if _, history := included[recordTypeFileVersionArchive]; history && !versions {
		return nil, fmt.Errorf("archive observations require FileVersions")
	}
	_, sources := included[recordTypeLocation]
	_, originals := included[recordTypeFileLocation]
	_, tracking := included[recordTypeTracking]
	if sources || originals || tracking {
		if !sources || !originals || !tracking || !files {
			return nil, fmt.Errorf("Location import requires Locations, FileLocations, tracking keys and Files together")
		}
	}
	_, positions := included[recordTypePosition]
	_, media := included[recordTypeMedia]
	if positions && !media {
		return nil, fmt.Errorf("Position import requires the Media group")
	}
	_, series := included[recordTypeSeries]
	_, parity := included[recordTypeParityShard]
	if (series || parity) && !media {
		return nil, fmt.Errorf("Media series import requires the Media group")
	}
	if parity && !series {
		return nil, fmt.Errorf("parity shard import requires Media series")
	}
	return included, nil
}

func clearImportedEntities(tx *gorm.DB, included map[string]struct{}) error {
	// Remove old organization and all saved-content history before numerical IDs can be reused.
	if _, files := included[recordTypeFile]; files {
		if err := invalidateLocationImport(tx); err != nil {
			return err
		}
		for _, model := range []any{&FileVersionArchive{}, &FileVersion{}, ModelFileTag, ModelFile} {
			if err := clearImportedModel(tx, model, "File metadata"); err != nil {
				return err
			}
		}
	}

	// Replace registered roots only when the complete original group was declared.
	if _, sources := included[recordTypeLocation]; sources {
		for _, model := range []any{&FileTrackingKey{}, &FileLocation{}, &Location{}} {
			if err := clearImportedModel(tx, model, "original metadata"); err != nil {
				return err
			}
		}
	}

	// Inventory replacement remains metadata-only and independent of the File tree.
	if _, positions := included[recordTypePosition]; positions {
		if err := clearImportedModel(tx, ModelPosition, "Positions"); err != nil {
			return err
		}
	}
	// Media series and their parity shards belong to the Media group.
	if _, media := included[recordTypeMedia]; media {
		for _, model := range []any{&ParityShard{}, &MediaSeries{}, ModelMedia} {
			if err := clearImportedModel(tx, model, "Media"); err != nil {
				return err
			}
		}
	}
	return nil
}

func detectLibraryImport(r io.Reader) (libraryImportFormat, io.Reader, error) {
	// Read only the first object key, then replay the consumed prefix to the selected decoder.
	reader := bufio.NewReader(r)
	var prefix bytes.Buffer
	read := func() (byte, error) {
		value, err := reader.ReadByte()
		if err == nil {
			prefix.WriteByte(value)
		}
		return value, err
	}
	readNonSpace := func() (byte, error) {
		for {
			value, err := read()
			if err != nil {
				return 0, err
			}
			if !strings.ContainsRune(" \t\r\n", rune(value)) {
				return value, nil
			}
		}
	}

	opening, err := readNonSpace()
	if err != nil {
		return 0, nil, fmt.Errorf("detect library import failed, %w", err)
	}
	if opening != '{' {
		return 0, nil, fmt.Errorf("detect library import failed, expected object")
	}
	quote, err := readNonSpace()
	if err != nil {
		return 0, nil, fmt.Errorf("detect library import failed, %w", err)
	}
	if quote != '"' {
		return 0, nil, fmt.Errorf("detect library import failed, expected first object key")
	}

	keyBytes := []byte{'"'}
	escaped := false
	for len(keyBytes) <= 256 {
		value, err := read()
		if err != nil {
			return 0, nil, fmt.Errorf("detect library import failed, %w", err)
		}
		keyBytes = append(keyBytes, value)
		if escaped {
			escaped = false
			continue
		}
		if value == '\\' {
			escaped = true
			continue
		}
		if value == '"' {
			break
		}
	}
	var key string
	if err := json.Unmarshal(keyBytes, &key); err != nil {
		return 0, nil, fmt.Errorf("detect library import failed, %w", err)
	}

	combined := io.MultiReader(bytes.NewReader(prefix.Bytes()), reader)
	switch key {
	case "type":
		return libraryImportJSONL, combined, nil
	case "files", "tapes", "positions":
		return libraryImportLegacyJSON, combined, nil
	default:
		return 0, nil, fmt.Errorf("detect library import failed, unknown first key %q", key)
	}
}

func exportJSONLRows[T any](
	ctx context.Context,
	db *gorm.DB,
	encoder *json.Encoder,
	recordType string,
	getID func(*T) int64,
) error {
	var cursor int64
	for {
		// Read and emit one cursor page before releasing it.
		rows := make([]*T, 0, batchSize)
		result := db.WithContext(ctx).Where("id > ?", cursor).Order("id ASC").Limit(batchSize).Find(&rows)
		if result.Error != nil {
			return fmt.Errorf("query library %s records failed, cursor=%d, %w", recordType, cursor, result.Error)
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := encoder.Encode(jsonlOutputRecord{Type: recordType, Data: row}); err != nil {
				return fmt.Errorf("encode library %s record failed, id=%d, %w", recordType, getID(row), err)
			}
		}
		cursor = getID(rows[len(rows)-1])
	}
}

func (l *Library) exportJSONLFiles(ctx context.Context, encoder *json.Encoder) error {
	var cursor int64
	hasCursor := false
	for {
		// Read one bounded File page and hydrate all of its Tag relations together.
		rows := make([]*fileRow, 0, batchSize)
		request := l.db.WithContext(ctx).Order("id ASC").Limit(batchSize)
		if hasCursor {
			request = request.Where("id > ?", cursor)
		}
		result := request.Find(&rows)
		if result.Error != nil {
			return fmt.Errorf("query library file records failed, cursor=%d, %w", cursor, result.Error)
		}
		if len(rows) == 0 {
			return nil
		}
		files := fileViews(rows)
		ids := make([]int64, 0, len(files))
		for _, file := range files {
			ids = append(ids, file.ID)
		}
		tags, err := l.mGetFileTags(ctx, l.db.WithContext(ctx), ids...)
		if err != nil {
			return fmt.Errorf("query exported File Tags failed, cursor=%d, %w", cursor, err)
		}

		// Emit each File with its embedded user metadata.
		for _, file := range files {
			file.Tags = tags[file.ID]
			if err := encoder.Encode(jsonlOutputRecord{Type: recordTypeFile, Data: file}); err != nil {
				return fmt.Errorf("encode library file record failed, id=%d, %w", file.ID, err)
			}
		}
		cursor = files[len(files)-1].ID
		hasCursor = true
	}
}

func validateJSONLEnd(scanner *bufio.Scanner, recordNumber int) error {
	if scanner.Scan() {
		return fmt.Errorf("unexpected data after library end record %d", recordNumber)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read data after library end record %d failed, %w", recordNumber, err)
	}
	return nil
}

func insertJSONLRows[T any](tx *gorm.DB, recordType string, rows []*T) error {
	if len(rows) == 0 {
		return nil
	}
	if result := tx.CreateInBatches(rows, importBatchSize); result.Error != nil {
		return fmt.Errorf("insert library %s records failed, %w", recordType, result.Error)
	}
	return nil
}
