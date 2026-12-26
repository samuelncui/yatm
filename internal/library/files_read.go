package library

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// FileReadFacts is a page-bounded metadata projection, not a saved File state.
type FileReadFacts struct {
	Original                                         *FileLocation
	Tracking                                         []*FileTrackingKey
	Size                                             *int64
	MtimeNS                                          *int64
	HasVersions, HasCopies, HasArchive, HasBadCopies bool
	CurrentCopies, CurrentArchive, CurrentBadCopies  bool
	LatestUnavailable                                bool
}

// Status derives the compact original, coverage and copy-health projection of one File's facts
// without publishing anything. original is the observed availability of its original, UNLINKED when
// nothing was observed; currentKnown reports that the live original still agrees with its recorded
// signature.
func (f *FileReadFacts) Status(original entity.OriginalAvailability, currentKnown bool) *entity.FilesStatus {
	// A retained association and saved content are independent of current filesystem availability.
	result := &entity.FilesStatus{Original: entity.OriginalAvailability_ORIGINAL_AVAILABILITY_UNLINKED, Archive: entity.FilesArchive_FILES_ARCHIVE_NONE, Current: entity.FilesCoverage_FILES_COVERAGE_NOT_APPLICABLE}
	if f == nil {
		return result
	}
	result.Original = original
	if f.Original != nil && original != entity.OriginalAvailability_ORIGINAL_AVAILABILITY_MISSING {
		result.Current = entity.FilesCoverage_FILES_COVERAGE_UNSPECIFIED
	}
	if currentKnown {
		result.Current = entity.FilesCoverage_FILES_COVERAGE_UNCOVERED
		if f.CurrentArchive {
			result.Current = entity.FilesCoverage_FILES_COVERAGE_COVERED
		}
	}
	hasArchive := f.archived(currentKnown)
	if hasArchive {
		result.Archive = entity.FilesArchive_FILES_ARCHIVE_AVAILABLE
	} else if f.Original != nil && !currentKnown && original != entity.OriginalAvailability_ORIGINAL_AVAILABILITY_MISSING {
		result.Archive = entity.FilesArchive_FILES_ARCHIVE_UNSPECIFIED
	}

	// Keep all applicable issues without deriving a health expiry or publishing new facts.
	bad := f.HasBadCopies || currentKnown && f.CurrentBadCopies
	if hasArchive && bad {
		result.Issues = append(result.Issues, entity.FilesIssue_FILES_ISSUE_PARTIAL_COPIES_UNAVAILABLE)
	}
	if !hasArchive && (f.HasVersions || f.HasCopies || currentKnown && f.CurrentCopies) {
		result.Issues = append(result.Issues, entity.FilesIssue_FILES_ISSUE_ALL_COPIES_UNAVAILABLE)
	}
	if f.LatestUnavailable {
		result.Issues = append(result.Issues, entity.FilesIssue_FILES_ISSUE_LATEST_VERSION_UNAVAILABLE)
	}
	return result
}

// LiveQueryContent returns the content facts a live query matches for one observed original: its
// recorded signature only while the observation still agrees with it, and whether that content has a
// restorable copy. Copies of earlier versions do not count, as in a search of the Library.
func (f *FileReadFacts) LiveQueryContent(currentKnown bool) ([]byte, bool) {
	if f == nil {
		return nil, false
	}
	var signature []byte
	if currentKnown && f.Original != nil {
		signature = f.Original.Signature
	}
	return signature, currentKnown && f.CurrentArchive
}

// archived reports a restorable saved copy, or one of the current content while that content is known.
func (f *FileReadFacts) archived(currentKnown bool) bool {
	return f.HasArchive || currentKnown && f.CurrentArchive
}

// fileListPage bounds one page read. A nil page reads every matching row.
type fileListPage struct {
	cursor string
	limit  int
}

// ListAllFileRows enumerates every matching child in one read, so a caller that presents a
// directory as one list walks it once instead of once per page.
func (l *Library) ListAllFileRows(ctx context.Context, parent int64, scope entity.FileScope, recursive bool, query string) (*FilePage, error) {
	return l.listFiles(ctx, parent, scope, recursive, query, nil)
}

// listFiles runs the one listing query both a bounded page and a complete listing use.
func (l *Library) listFiles(ctx context.Context, parent int64, scope entity.FileScope, recursive bool, query string, page *fileListPage) (*FilePage, error) {
	compiled, err := l.CompileFilesQuery(query)
	if err != nil {
		return nil, err
	}
	return l.listFileQuery(ctx, parent, scope, recursive, compiled, page)
}

func (l *Library) listFileQuery(ctx context.Context, parent int64, scope entity.FileScope, recursive bool, query *FilesQuery, page *fileListPage) (*FilePage, error) {
	// Freeze the effective visibility and query in the continuation identity.
	scope, err := l.ResolveFileScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	expression := query.catalog
	input := fmt.Sprintf("rows/%d/%d/%t/%s", parent, scope, recursive, query.Text)
	after, afterID, present := "", int64(0), false
	if page != nil {
		after, afterID, present, err = decodePageCursor(page.cursor, fileListCursorKind, input)
		if err != nil {
			return nil, err
		}
	}

	// Recursive membership stays in the database; only the requested rows are materialized. Every File is
	// under the root, so a recursive listing from there names no members: the clause would list them all
	// for every page.
	db := filterFileScope(l.readDB().WithContext(ctx).Model(ModelFile), scope)
	switch {
	case !recursive:
		db = db.Where("parent_id = ?", parent)
	case parent != 0:
		db = db.Where(`files.id IN (WITH RECURSIVE descendants(id) AS (
			SELECT id FROM files WHERE parent_id = ? UNION SELECT files.id FROM files JOIN descendants ON files.parent_id = descendants.id
		) SELECT id FROM descendants)`, parent)
	}
	if expression != nil {
		db = db.Where(expression)
	}
	if present {
		db = db.Where("(name, id) > (?, ?)", after, afterID)
	}

	// Filter the complete predicate before the look-ahead row determines continuation.
	result := &FilePage{Scope: scope}
	rows := make([]*fileRow, 0)
	if page == nil {
		if err := db.Order("name, id").Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("list File rows failed, %w", err)
		}
		result.Files = fileViews(rows)
		return result, nil
	}
	if err := db.Order("name, id").Limit(page.limit + 1).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list File rows failed, %w", err)
	}
	result.Files = fileViews(rows)
	page2 := result
	if len(page2.Files) > page.limit {
		page2.Files = page2.Files[:page.limit]
		last := page2.Files[len(page2.Files)-1]
		page2.NextCursor = encodePageCursor(fileListCursorKind, input, last.Name, last.ID)
	}
	return page2, nil
}

// ReadFileRows loads persisted identity and organization without presentation facts.
func (l *Library) ReadFileRows(ctx context.Context, ids []int64) (map[int64]*File, error) {
	result := make(map[int64]*File, len(ids))
	ids = uniqueFileIDs(ids)
	for batch := range slices.Chunk(ids, batchSize) {
		var rows []*fileRow
		if err := l.readDB().WithContext(ctx).Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("read File rows failed, %w", err)
		}
		for _, row := range rows {
			result[row.ID] = row.file()
		}
	}
	return result, nil
}

// ReadSavedFiles states which of the Files have a saved version.
func (l *Library) ReadSavedFiles(ctx context.Context, ids []int64) (map[int64]bool, error) {
	result := make(map[int64]bool, len(ids))
	for batch := range slices.Chunk(uniqueFileIDs(ids), batchSize) {
		var saved []int64
		if err := l.readDB().WithContext(ctx).Model(&FileVersion{}).Where("file_id IN ?", batch).Distinct().Pluck("file_id", &saved).Error; err != nil {
			return nil, fmt.Errorf("read saved Files failed, %w", err)
		}
		for _, id := range saved {
			result[id] = true
		}
	}
	return result, nil
}

// CheckFileDirectory validates one logical Library directory from its row alone, without
// physical-fact hydration. The root and Trash are directories.
func (l *Library) CheckFileDirectory(ctx context.Context, id int64) error {
	if id < TrashFileID {
		return ErrInvalidDirectory
	}
	if id == 0 {
		return nil
	}
	rows, err := l.ReadFileRows(ctx, []int64{id})
	if err != nil {
		return err
	}
	file := rows[id]
	if file == nil {
		return ErrFileNotFound
	}
	if file.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
		return ErrNotDirectory
	}
	return nil
}

// ListFileRows applies filters before pagination without loading omitted projections.
func (l *Library) ListFileRows(ctx context.Context, parent int64, scope entity.FileScope, recursive bool, query, cursor string, limit int64) (*FilePage, error) {
	pageLimit, err := normalizeFileSearchLimit(limit)
	if err != nil {
		return nil, err
	}
	return l.listFiles(ctx, parent, scope, recursive, query, &fileListPage{cursor: cursor, limit: pageLimit})
}

// ListFileQueryRows keeps candidate pagination identical while reusing the request's compilation.
func (l *Library) ListFileQueryRows(ctx context.Context, parent int64, scope entity.FileScope, recursive bool, query *FilesQuery, cursor string, limit int64) (*FilePage, error) {
	pageLimit, err := normalizeFileSearchLimit(limit)
	if err != nil {
		return nil, err
	}
	return l.listFileQuery(ctx, parent, scope, recursive, query, &fileListPage{cursor: cursor, limit: pageLimit})
}

// factsBatch bounds the Files whose facts are read together.
const factsBatch = 1000

// copyFacts tells which copies of one content the Media hold.
type copyFacts struct{ any, healthy, bad bool }

// ReadFileFacts fetches only requested attribute/status dependencies in bounded batches.
func (l *Library) ReadFileFacts(ctx context.Context, ids []int64, attributes, status bool) (map[int64]*FileReadFacts, error) {
	// Original associations serve attributes and live status; they never assert current existence.
	ids = uniqueFileIDs(ids)
	result := make(map[int64]*FileReadFacts, len(ids))
	for _, id := range ids {
		result[id] = &FileReadFacts{}
	}
	tx := l.readDB().WithContext(ctx)
	for batch := range slices.Chunk(ids, factsBatch) {
		var originals []*FileLocation
		if err := tx.Where("file_id IN ?", batch).Find(&originals).Error; err != nil {
			return nil, err
		}
		for _, original := range originals {
			facts := result[original.FileID]
			facts.Original = original
			if attributes {
				facts.Size, facts.MtimeNS = &original.Size, &original.MtimeNS
			}
		}

		// The status covers the whole history of a File; the attributes need it only without an original.
		saved := batch
		if !status {
			saved = slices.DeleteFunc(slices.Clone(batch), func(id int64) bool { return !attributes || result[id].Original != nil })
		}
		versions, err := versionsLatestFirst(tx, saved)
		if err != nil {
			return nil, err
		}
		for _, version := range versions {
			facts := result[version.FileID]
			if attributes && facts.Size == nil {
				facts.Size, facts.MtimeNS = &version.Size, &version.MtimeNS
			}
		}
		if !status {
			continue
		}
		if err := l.readStatusFacts(tx, result, originals, versions); err != nil {
			return nil, err
		}
		tracking, err := l.ReadFileTrackingKeys(ctx, batch)
		if err != nil {
			return nil, err
		}
		for id, keys := range tracking {
			result[id].Tracking = keys
		}
	}
	return result, nil
}

// readStatusFacts looks each content of the originals and versions up once and tells which copies of it exist.
// The versions of a File come from the most recently saved one.
func (l *Library) readStatusFacts(tx *gorm.DB, facts map[int64]*FileReadFacts, originals []*FileLocation, versions []*FileVersion) error {
	copies := make(map[string]copyFacts, len(originals)+len(versions))
	for _, original := range originals {
		copies[string(original.Signature)] = copyFacts{}
	}
	for _, version := range versions {
		copies[string(version.Signature)] = copyFacts{}
	}
	delete(copies, "")
	for signatures := range slices.Chunk(slices.Collect(maps.Keys(copies)), factsBatch) {
		var held []struct {
			Signature    []byte
			HealthStatus entity.PositionHealth
		}
		values := make([][]byte, 0, len(signatures))
		for _, signature := range signatures {
			values = append(values, []byte(signature))
		}
		if err := tx.Model(ModelPosition).Distinct("signature", "health_status").
			Where("signature IN ? AND is_dir = ?", values, false).Scan(&held).Error; err != nil {
			return fmt.Errorf("read the copies of Files failed, %w", err)
		}
		for _, row := range held {
			found := copies[string(row.Signature)]
			healthy := row.HealthStatus == entity.PositionHealth_POSITION_HEALTH_HEALTHY
			copies[string(row.Signature)] = copyFacts{any: true, healthy: found.healthy || healthy, bad: found.bad || !healthy}
		}
	}

	for _, original := range originals {
		current, file := copies[string(original.Signature)], facts[original.FileID]
		file.CurrentCopies, file.CurrentArchive, file.CurrentBadCopies = current.any, current.healthy, current.bad
	}
	for _, version := range versions {
		content, file := copies[string(version.Signature)], facts[version.FileID]
		if !file.HasVersions {
			file.LatestUnavailable = !content.healthy
		}
		file.HasVersions, file.HasCopies = true, file.HasCopies || content.any
		file.HasArchive, file.HasBadCopies = file.HasArchive || content.healthy, file.HasBadCopies || content.bad
	}
	return nil
}

// ReadFileAncestors returns navigation metadata without loading any content projection.
func (l *Library) ReadFileAncestors(ctx context.Context, id int64) ([]*File, error) {
	return listFileRowParents(l.readDB().WithContext(ctx), id)
}

// FileRowTime uses the metadata timestamp only for logical directories.
func FileRowTime(file *File) int64 { return file.UpdatedAtNS }
