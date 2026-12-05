package library

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// ArchiveImportResult summarizes one explicit inventory admission without retaining a tree-sized result.
type ArchiveImportResult struct {
	Files           int64
	Directories     int64
	SkippedFiles    int64
	ExistingFiles   int64
	SkippedUnsigned int64
}

func (l *Library) ListContentCopies(ctx context.Context, signature []byte, after int64, limit int) ([]*Position, bool, error) {
	if len(signature) == 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, false, fmt.Errorf("invalid content copy page")
	}
	var values []*Position
	if err := l.readDB().WithContext(ctx).Where("signature = ? AND is_dir = ? AND id > ?", signature, false, after).
		Order("id").Limit(limit + 1).Find(&values).Error; err != nil {
		return nil, false, err
	}
	more := len(values) > limit
	if more {
		values = values[:limit]
	}
	return values, more, nil
}

func (l *Library) ListContentDuplicates(ctx context.Context, signature []byte, after int64, limit int) ([]*File, bool, error) {
	if len(signature) == 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, false, fmt.Errorf("invalid duplicate content page")
	}
	db := l.readDB().WithContext(ctx)
	originals := db.Model(&FileLocation{}).Select("1").Where("file_locations.file_id = files.id AND signature = ?", signature)
	versions := db.Model(&FileVersion{}).Select("1").Where("file_versions.file_id = files.id AND signature = ?", signature)
	var rows []*fileRow
	if err := db.Where("id > ? AND (EXISTS (?) OR EXISTS (?))", after, originals, versions).Order("id").Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, false, err
	}
	files := fileViews(rows)
	more := len(files) > limit
	if more {
		files = files[:limit]
	}
	return files, more, nil
}

// ImportArchivePositions explicitly creates independent catalog objects from physical inventory.
// Historical archive time is unknown; observing a copy is not a new backup operation.
func (l *Library) ImportArchivePositions(ctx context.Context, ids []int64) (*ArchiveImportResult, error) {
	return l.ImportArchivePositionSelection(ctx, ids, nil, false)
}

// ImportArchivePositionSelection imports explicit files and the signed regular descendants of selected directories.
// A nil mediaID leaves the selection unrestricted; a set one rejects roots from another Media.
// dryRun reports the outcomes from the stored facts on the reader pool and changes nothing.
func (l *Library) ImportArchivePositionSelection(ctx context.Context, ids []int64, mediaID *int64, dryRun bool) (*ArchiveImportResult, error) {
	// A report reads in one transaction on the reader pool and never takes the Catalog's write
	// transaction, so other writes proceed while it runs.
	if dryRun {
		var result *ArchiveImportResult
		if err := l.readDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			roots, err := resolveArchiveImportRoots(tx, ids, mediaID)
			if err != nil {
				return err
			}
			result, err = reportArchiveImport(tx, roots)
			return err
		}); err != nil {
			return nil, err
		}
		return result, nil
	}

	// Check the complete request before admitting anything from it.
	read := l.readDB().WithContext(ctx)
	roots, err := resolveArchiveImportRoots(read, ids, mediaID)
	if err != nil {
		return nil, err
	}
	media := make(map[int64]*Media)
	for _, root := range roots {
		if _, err := loadArchiveImportMedia(read, media, root); err != nil {
			return nil, err
		}
	}

	// Admit the selected copies in order, committing bounded batches; a failure keeps the finished
	// batches, and a repeat counts their content as existing and reuses their directories.
	admission := &archiveAdmission{db: l.db.WithContext(ctx), result: new(ArchiveImportResult)}
	for _, root := range roots {
		if !root.IsDir {
			if err := admission.add(media[root.MediaID], root); err != nil {
				return nil, err
			}
			continue
		}
		if err := admission.addDirectory(read, media[root.MediaID], root.Path); err != nil {
			return nil, err
		}
	}
	if err := admission.commit(); err != nil {
		return nil, err
	}
	return admission.result, nil
}

// loadArchiveImportMedia returns the Media of root, loaded once per request, and checks the root
// before anything is admitted from it: an explicit file must carry recorded content.
func loadArchiveImportMedia(tx *gorm.DB, media map[int64]*Media, root *Position) (*Media, error) {
	stored := media[root.MediaID]
	if stored == nil {
		stored = new(Media)
		if err := tx.First(stored, root.MediaID).Error; err != nil {
			return nil, fmt.Errorf("load archive Media failed, id=%d, %w", root.MediaID, err)
		}
		if _, err := archiveImportDirectory(stored); err != nil {
			return nil, err
		}
		media[root.MediaID] = stored
	}
	if !root.IsDir && len(root.Signature) == 0 {
		return nil, fmt.Errorf("Position %d has no archived content identity", root.ID)
	}
	return stored, nil
}

// resolveArchiveImportRoots resolves the bounded selection, or a Media's top-level directories when none is given.
func resolveArchiveImportRoots(tx *gorm.DB, ids []int64, mediaID *int64) ([]*Position, error) {
	ids = uniqueFileIDs(ids)
	if mediaID != nil {
		if *mediaID <= 0 {
			return nil, fmt.Errorf("import Media ID is invalid, value=%d", *mediaID)
		}
		if len(ids) == 0 {
			var roots []*Position
			if err := tx.Where("media_id = ? AND is_dir = ? AND parent_path = ?", *mediaID, true, "").
				Order("path").Find(&roots).Error; err != nil {
				return nil, fmt.Errorf("load Media import roots failed, media_id=%d, %w", *mediaID, err)
			}
			if len(roots) == 0 {
				return nil, fmt.Errorf("Media %d has no recorded top-level directory to import", *mediaID)
			}
			return roots, nil
		}
	}
	if len(ids) == 0 || len(ids) > 1000 {
		return nil, fmt.Errorf("select between 1 and 1000 archive positions")
	}

	// Resolve and order the bounded selection before pruning descendants of selected directories.
	var roots []*Position
	if err := tx.Where("id IN ?", ids).Find(&roots).Error; err != nil {
		return nil, fmt.Errorf("load archive position selection failed, %w", err)
	}
	if len(roots) != len(ids) {
		return nil, fmt.Errorf("archive position selection changed; refresh Media and try again")
	}
	if mediaID != nil {
		for _, root := range roots {
			if root.MediaID != *mediaID {
				return nil, fmt.Errorf("selected Position %d belongs to another Media", root.ID)
			}
		}
	}
	// Order "/" before every other byte so each directory's descendants directly follow it.
	sort.Slice(roots, func(i, j int) bool {
		if roots[i].MediaID != roots[j].MediaID {
			return roots[i].MediaID < roots[j].MediaID
		}
		return strings.ReplaceAll(roots[i].Path, "/", "\x00") < strings.ReplaceAll(roots[j].Path, "/", "\x00")
	})
	return pruneArchiveImportRoots(roots), nil
}

func pruneArchiveImportRoots(roots []*Position) []*Position {
	result := make([]*Position, 0, len(roots))
	var mediaID int64
	var directory string
	for _, root := range roots {
		if root.MediaID != mediaID {
			mediaID, directory = root.MediaID, ""
		}
		if directory != "" && strings.HasPrefix(root.Path, directory) {
			continue
		}
		result = append(result, root)
		if root.IsDir {
			directory = archiveDirectoryPrefix(root.Path)
		} else {
			directory = ""
		}
	}
	return result
}

// archiveImportDirectory is the Media's identity, which names its import directory as a real File component.
func archiveImportDirectory(media *Media) (string, error) {
	if err := entity.ValidatePathComponent(media.Identity); err != nil {
		return "", fmt.Errorf("invalid Media import directory %q, %w", media.Identity, err)
	}
	return media.Identity, nil
}

// archiveImportBatchSize bounds the copies one admission batch commits. Each commit writes again
// every index page the batch changed, and new signatures land on random pages of the signature
// index, so a batch admits many copies; reads and statements stay at positionBatchSize.
const archiveImportBatchSize = 50 * positionBatchSize

// archiveAdmission creates the new Files of one admission in the order the copies are admitted,
// committing each batch of copies on its own. Consecutive copies mostly share their parents, so it
// keeps the directories the previous new File resolved: a resolved name never changes during the
// admission, because the names before it stay taken by non-directories and the directory it names
// stays a directory.
type archiveAdmission struct {
	db      *gorm.DB
	result  *ArchiveImportResult
	pending []archiveImportCopy
	parents []archiveImportParent
}

// archiveImportCopy is a selected copy with its Media.
type archiveImportCopy struct {
	media *Media
	copy  *Position
}

// archiveImportParent is one directory of a logical path as requested, with the directory it
// resolved to.
type archiveImportParent struct {
	name string
	id   int64
}

// addDirectory adds the regular descendants of directory in path pages. A selected directory
// without a signed descendant admits nothing and is reported, not mirrored.
func (a *archiveAdmission) addDirectory(read *gorm.DB, media *Media, directory string) error {
	signed, after := false, ""
	for {
		var copies []*Position
		query := archiveDirectoryRange(read.Where("media_id = ? AND is_dir = ? AND path > ?", media.ID, false, after), directory)
		if err := query.Order("path").Limit(positionBatchSize).Find(&copies).Error; err != nil {
			return fmt.Errorf("list archive directory failed, media_id=%d path=%q, %w", media.ID, directory, err)
		}
		if len(copies) == 0 {
			break
		}
		for _, copy := range copies {
			if len(copy.Signature) == 0 {
				a.result.SkippedFiles++
				continue
			}
			signed = true
			if err := a.add(media, copy); err != nil {
				return err
			}
		}
		after = copies[len(copies)-1].Path
	}
	if !signed {
		a.result.SkippedUnsigned++
	}
	return nil
}

// add queues a signed copy and commits the batch it completes.
func (a *archiveAdmission) add(media *Media, copy *Position) error {
	a.pending = append(a.pending, archiveImportCopy{media: media, copy: copy})
	if len(a.pending) < archiveImportBatchSize {
		return nil
	}
	return a.commit()
}

// commit admits the queued copies in one transaction. A repeated attempt drops the directories it
// kept and resolves them again in the committed Library.
func (a *archiveAdmission) commit() error {
	if len(a.pending) == 0 {
		return nil
	}
	var batch *archiveImportBatch
	if err := resource.WriteTransaction(a.db, func(tx *gorm.DB) error {
		if batch != nil {
			a.parents = nil
		}
		batch = &archiveImportBatch{tx: tx, unsaved: make(map[int64][]*archiveImportFile), names: make(map[int64]map[string]bool)}
		return a.admit(batch)
	}); err != nil {
		return err
	}
	a.result.Files += batch.counted.Files
	a.result.ExistingFiles += batch.counted.ExistingFiles
	a.result.Directories += batch.counted.Directories
	a.pending = a.pending[:0]
	return nil
}

// admit admits the queued copies in order. A copy whose signature the Library already holds as a
// version, including one this admission created, is counted as existing instead of admitted.
func (a *archiveAdmission) admit(batch *archiveImportBatch) error {
	signatures := make([][]byte, 0, len(a.pending))
	for _, queued := range a.pending {
		signatures = append(signatures, queued.copy.Signature)
	}
	held := make(map[string]bool, len(signatures))
	for chunk := range slices.Chunk(signatures, positionBatchSize) {
		var stored [][]byte
		if err := batch.tx.Model(&FileVersion{}).Distinct("signature").Where("signature IN ?", chunk).Pluck("signature", &stored).Error; err != nil {
			return fmt.Errorf("find imported content failed, %w", err)
		}
		for _, signature := range stored {
			held[string(signature)] = true
		}
	}

	// Queue the new Files under their parents, creating missing directories in admission order.
	versions := make([]*FileVersion, 0, len(a.pending))
	files := make([]*archiveImportFile, 0, len(a.pending))
	for _, queued := range a.pending {
		copy := queued.copy
		if held[string(copy.Signature)] {
			batch.counted.ExistingFiles++
			continue
		}
		held[string(copy.Signature)] = true
		parts := strings.Split(path.Join("Unforged", queued.media.Identity, copy.Path), "/")
		parentID, err := a.parent(batch, parts[:len(parts)-1])
		if err != nil {
			return err
		}
		file := &archiveImportFile{name: parts[len(parts)-1],
			row: &fileRow{ParentID: parentID, Name: parts[len(parts)-1], Kind: entity.FileKind_FILE_KIND_REGULAR}}
		batch.queue(file)
		files = append(files, file)
		versions = append(versions, &FileVersion{Signature: copy.Signature, Size: copy.Size,
			Mode: copy.FileDetail.GetMode(), MtimeNS: copy.FileDetail.GetMtimeNs()})
		batch.counted.Files++
	}

	// Insert the remaining Files, then their saved content.
	if err := batch.flush(); err != nil {
		return err
	}
	for index, file := range files {
		versions[index].FileID = file.row.ID
	}
	if err := batch.tx.CreateInBatches(versions, positionBatchSize).Error; err != nil {
		return fmt.Errorf("create FileVersion failed, %w", err)
	}
	return nil
}

// parent returns the directory of a requested logical path, resolving each directory beyond those
// the previous new File shares.
func (a *archiveAdmission) parent(batch *archiveImportBatch, directories []string) (int64, error) {
	kept := 0
	for kept < len(a.parents) && kept < len(directories) && a.parents[kept].name == directories[kept] {
		kept++
	}
	a.parents = a.parents[:kept]
	parentID := Root.ID
	if kept > 0 {
		parentID = a.parents[kept-1].id
	}
	for _, name := range directories[kept:] {
		id, err := batch.directory(parentID, name)
		if err != nil {
			return 0, err
		}
		a.parents = append(a.parents, archiveImportParent{name: name, id: id})
		parentID = id
	}
	return parentID, nil
}

// archiveImportBatch writes one admission batch, assuming that the names it gives are free. The
// unique parent/name index rejects a taken one; the batch then reads what the parent holds and
// resolves the name as creation does: a directory joins a directory of that name, and any other
// collision receives the next numbered name.
type archiveImportBatch struct {
	tx      *gorm.DB
	counted ArchiveImportResult
	// unsaved holds the Files queued under each parent in admission order, and parents the order
	// in which the parents first received one.
	unsaved map[int64][]*archiveImportFile
	parents []int64
	// names holds every name of the parents whose collisions this batch resolved.
	names map[int64]map[string]bool
}

// archiveImportFile is a queued File with the name its copy requests.
type archiveImportFile struct {
	name string
	row  *fileRow
}

func (b *archiveImportBatch) queue(file *archiveImportFile) {
	parent := file.row.ParentID
	if len(b.unsaved[parent]) == 0 {
		b.parents = append(b.parents, parent)
	}
	b.unsaved[parent] = append(b.unsaved[parent], file)
}

// directory resolves name under parentID: it creates the directory, joins an existing one or tries
// the next numbered name. The parent's queued Files precede the directory in admission order, so
// they are inserted first and take their names before it.
func (b *archiveImportBatch) directory(parentID int64, name string) (int64, error) {
	if err := b.insert(b.take(parentID)); err != nil {
		return 0, err
	}
	var id int64
	_, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		row := &fileRow{ParentID: parentID, Name: candidate, Kind: entity.FileKind_FILE_KIND_DIRECTORY}
		err := b.tx.Create(row).Error
		if err == nil {
			id = row.ID
			b.counted.Directories++
			b.learn(parentID, candidate)
			return false, nil
		}
		if !resource.UniqueViolation(err) {
			return false, fmt.Errorf("create imported directory failed, %w", err)
		}
		var held fileRow
		if err := b.tx.Select("id", "kind").Where("parent_id = ? AND name = ?", parentID, candidate).Take(&held).Error; err != nil {
			return false, fmt.Errorf("read colliding Library entry failed, %w", err)
		}
		if held.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
			return true, nil
		}
		id = held.ID
		return false, nil
	})
	return id, err
}

// take removes and returns the Files queued under parentID.
func (b *archiveImportBatch) take(parentID int64) []*archiveImportFile {
	files := b.unsaved[parentID]
	delete(b.unsaved, parentID)
	return files
}

// flush inserts every queued File.
func (b *archiveImportBatch) flush() error {
	var files []*archiveImportFile
	for _, parent := range b.parents {
		files = append(files, b.take(parent)...)
	}
	b.parents = nil
	return b.insert(files)
}

// insert writes Files in multi-row statements. A statement the unique index rejects is written
// again after its names are resolved: first against the names this batch knows, then, if a
// concurrent writer took one meanwhile, against names read again.
func (b *archiveImportBatch) insert(files []*archiveImportFile) error {
	for chunk := range slices.Chunk(files, positionBatchSize) {
		rows := make([]*fileRow, 0, len(chunk))
		for _, file := range chunk {
			rows = append(rows, file.row)
		}
		for attempt := 0; ; attempt++ {
			err := b.tx.Create(rows).Error
			if err == nil {
				break
			}
			if !resource.UniqueViolation(err) {
				return fmt.Errorf("create imported Files failed, %w", err)
			}
			if err := b.rename(chunk, attempt > 0); err != nil {
				return err
			}
		}
		for _, row := range rows {
			b.learn(row.ParentID, row.Name)
		}
	}
	return nil
}

// rename gives the Files of a rejected statement free names, in order, under the parents where a
// name collides with a stored entry or with an earlier File of the statement.
func (b *archiveImportBatch) rename(files []*archiveImportFile, reread bool) error {
	parents := make([]int64, 0, len(files))
	names := make([]string, 0, len(files))
	requested := make(map[int64]map[string]bool)
	conflicted := make(map[int64]bool)
	for _, file := range files {
		parent := file.row.ParentID
		if requested[parent] == nil {
			requested[parent] = make(map[string]bool)
			parents = append(parents, parent)
		}
		if requested[parent][file.name] {
			conflicted[parent] = true
		}
		requested[parent][file.name] = true
		names = append(names, file.name)
	}
	var held []*fileRow
	if err := b.tx.Select("parent_id").Where("parent_id IN ? AND name IN ?", parents, names).Find(&held).Error; err != nil {
		return fmt.Errorf("read colliding Library names failed, %w", err)
	}
	for _, row := range held {
		conflicted[row.ParentID] = true
	}
	if len(conflicted) == 0 {
		return fmt.Errorf("imported Files collide with no stored name")
	}
	for parent := range conflicted {
		if b.names[parent] != nil && !reread {
			continue
		}
		var stored []string
		if err := b.tx.Model(ModelFile).Where("parent_id = ?", parent).Pluck("name", &stored).Error; err != nil {
			return fmt.Errorf("read Library directory names failed, id=%d, %w", parent, err)
		}
		b.names[parent] = make(map[string]bool, len(stored))
		for _, name := range stored {
			b.names[parent][name] = true
		}
	}
	taken := make(map[int64]map[string]bool, len(conflicted))
	for _, file := range files {
		parent := file.row.ParentID
		if !conflicted[parent] {
			continue
		}
		if taken[parent] == nil {
			taken[parent] = make(map[string]bool)
		}
		file.row.Name, _ = entity.ResolveName(file.name, func(candidate string) (bool, error) {
			return b.names[parent][candidate] || taken[parent][candidate], nil
		})
		taken[parent][file.row.Name] = true
	}
	return nil
}

// learn records a name this batch wrote under a parent whose names it holds.
func (b *archiveImportBatch) learn(parentID int64, name string) {
	if names := b.names[parentID]; names != nil {
		names[name] = true
	}
}

// archiveDirectoryRange restricts a Position query to the paths beneath directory.
func archiveDirectoryRange(query *gorm.DB, directory string) *gorm.DB {
	low, high := archiveDirectoryBounds(directory)
	if high == "" {
		return query
	}
	return query.Where("path >= ? AND path < ?", low, high)
}

// archiveDirectoryBounds are the paths beneath directory as a byte range from low up to high,
// excluded; SQLite LIKE would ignore ASCII case. An empty high means the whole Media.
func archiveDirectoryBounds(directory string) (string, string) {
	prefix := archiveDirectoryPrefix(directory)
	if prefix == "" {
		return "", ""
	}
	return prefix, strings.TrimSuffix(prefix, "/") + "0"
}

func archiveDirectoryPrefix(directory string) string {
	if directory == "" || strings.HasSuffix(directory, "/") {
		return directory
	}
	return directory + "/"
}

// CreateArchiveFile allocates a raw input's logical identity before any physical transfer.
func (l *Library) CreateArchiveFile(ctx context.Context, targetPath string) (*File, error) {
	if err := entity.ValidateRelativePath(targetPath); err != nil {
		return nil, err
	}
	// Independent Jobs allocate names concurrently; the naming numbers past a name another Job took
	// or joins its directory.
	return createImportedFile(l.db.WithContext(ctx), path.Join("Unforged", "Archive", targetPath))
}
