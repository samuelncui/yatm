package library

import (
	"context"
	"errors"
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
	SkippedUnsigned int64
	// Merged counts the copies recorded on the File already at their Library path.
	Merged int64
}

func (l *Library) ListContentCopies(ctx context.Context, signature []byte, after int64, limit int) ([]*Position, bool, error) {
	if len(signature) == 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, false, fmt.Errorf("%w of content copies", ErrInvalidPage)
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
		return nil, false, fmt.Errorf("%w of duplicate content", ErrInvalidPage)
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
	return l.ImportArchivePositionSelection(ctx, ids, nil)
}

// ImportArchivePositionSelection imports explicit files and the signed regular descendants of selected directories.
// A nil mediaID leaves the selection unrestricted; a set one rejects roots from another Media, and
// without a selection it admits every recorded copy on that Media.
// Each copy finds its File by Library path only, never by content.
func (l *Library) ImportArchivePositionSelection(ctx context.Context, ids []int64, mediaID *int64) (*ArchiveImportResult, error) {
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
	// batches, and a repeat merges their copies into the Files they created and reuses their directories.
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

// resolveArchiveImportRoots resolves the bounded selection, or the whole Media when none is given.
func resolveArchiveImportRoots(tx *gorm.DB, ids []int64, mediaID *int64) ([]*Position, error) {
	ids = uniqueFileIDs(ids)
	if mediaID != nil {
		if *mediaID <= 0 {
			return nil, fmt.Errorf("import Media ID is invalid, value=%d", *mediaID)
		}
		if len(ids) == 0 {
			// The Media root has no Position; the empty directory path stands for the whole Media.
			return []*Position{{MediaID: *mediaID, IsDir: true}}, nil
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
		batch = &archiveImportBatch{tx: tx, unsaved: make(map[int64][]*archiveImportFile), names: make(map[int64]map[string]*fileRow)}
		return a.admit(batch)
	}); err != nil {
		return err
	}
	a.result.Files += batch.counted.Files
	a.result.Merged += batch.counted.Merged
	a.result.Directories += batch.counted.Directories
	a.pending = a.pending[:0]
	return nil
}

// admit admits the queued copies in order, each at its Library path: a regular File already there,
// including one this admission created, takes the copy's content as a version instead of a new File.
func (a *archiveAdmission) admit(batch *archiveImportBatch) error {
	// Queue a File for each copy under its parents, creating missing directories in admission order.
	files := make([]*archiveImportFile, 0, len(a.pending))
	for _, queued := range a.pending {
		parts := strings.Split(path.Join("Unforged", queued.media.Identity, queued.copy.Path), "/")
		parentID, err := a.parent(batch, parts[:len(parts)-1])
		if err != nil {
			return err
		}
		file := &archiveImportFile{name: parts[len(parts)-1], copy: queued.copy,
			row: &fileRow{ParentID: parentID, Name: parts[len(parts)-1], Kind: entity.FileKind_FILE_KIND_REGULAR}}
		batch.queue(file)
		files = append(files, file)
	}

	// Insert the remaining Files, which settles the File each copy merges into.
	if err := batch.flush(); err != nil {
		return err
	}

	// Record each copy's content on its File; content that File already holds, or that this batch
	// already records on it, adds nothing, as the admission knows no archive time.
	held, err := heldVersions(batch.tx, files)
	if err != nil {
		return err
	}
	versions := make([]*FileVersion, 0, len(files))
	for _, file := range files {
		fileID := file.row.ID
		if file.into != nil {
			fileID = file.into.ID
			batch.counted.Merged++
		} else {
			batch.counted.Files++
		}
		key := fileVersionKey{fileID: fileID, signature: string(file.copy.Signature)}
		if held[key] {
			continue
		}
		held[key] = true
		versions = append(versions, &FileVersion{FileID: fileID, Signature: file.copy.Signature, Size: file.copy.Size,
			Mode: file.copy.FileDetail.GetMode(), MtimeNS: file.copy.FileDetail.GetMtimeNs()})
	}
	if err := batch.tx.CreateInBatches(versions, positionBatchSize).Error; err != nil {
		return fmt.Errorf("create FileVersion failed, %w", err)
	}
	return nil
}

// fileVersionKey is a File and one content it holds.
type fileVersionKey struct {
	fileID    int64
	signature string
}

// heldVersions reads the contents the stored Files that copies merge into already hold. Files this
// batch created hold nothing yet.
func heldVersions(tx *gorm.DB, files []*archiveImportFile) (map[fileVersionKey]bool, error) {
	held := make(map[fileVersionKey]bool)
	seen := make(map[int64]bool)
	var ids []int64
	for _, file := range files {
		if file.into != nil && file.into.ID != 0 && !seen[file.into.ID] {
			seen[file.into.ID] = true
			ids = append(ids, file.into.ID)
		}
	}
	for chunk := range slices.Chunk(ids, positionBatchSize) {
		var rows []struct {
			FileID    int64
			Signature []byte
		}
		if err := tx.Model(&FileVersion{}).Select("file_id", "signature").Where("file_id IN ?", chunk).Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("read merged File versions failed, %w", err)
		}
		for _, row := range rows {
			held[fileVersionKey{fileID: row.FileID, signature: string(row.Signature)}] = true
		}
	}
	return held, nil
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

// errImportNameTaken rolls back a multi-row insert that skipped a File whose name is taken.
var errImportNameTaken = errors.New("imported File name is taken")

// archiveImportBatch writes one admission batch, assuming that the names it gives are free. The
// unique parent/name index skips a taken one; the batch then reads what the parent holds and
// resolves the name along its numbered names: a directory joins the first directory, and a File's
// copy merges into the first regular File or takes the first free name, past any other entry.
type archiveImportBatch struct {
	tx      *gorm.DB
	counted ArchiveImportResult
	// unsaved holds the Files queued under each parent in admission order, and parents the order
	// in which the parents first received one.
	unsaved map[int64][]*archiveImportFile
	parents []int64
	// names holds every entry, by name, of the parents whose collisions this batch resolved.
	names map[int64]map[string]*fileRow
}

// archiveImportFile is a queued File with its copy and the name the copy requests.
type archiveImportFile struct {
	name string
	copy *Position
	row  *fileRow
	// into is the regular File the copy merges into, at the requested name or the first numbered
	// one past other entries, stored or queued earlier in the same statement; row is not inserted.
	into *fileRow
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
		result := b.tx.Clauses(uniqueFileName).Create(row)
		if result.Error != nil {
			return false, fmt.Errorf("create imported directory failed, %w", result.Error)
		}
		if result.RowsAffected > 0 {
			id = row.ID
			b.counted.Directories++
			b.learn(row)
			return false, nil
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

// insert writes Files in multi-row statements, each in a nested transaction. A statement that skipped a
// taken name is rolled back and written again after its Files are resolved: first against the names
// this batch knows, then, if a concurrent writer took one meanwhile, against names read again. A File
// that merges into another is left out of the statement.
func (b *archiveImportBatch) insert(files []*archiveImportFile) error {
	for chunk := range slices.Chunk(files, positionBatchSize) {
		for attempt := 0; ; attempt++ {
			rows := make([]*fileRow, 0, len(chunk))
			for _, file := range chunk {
				if file.into == nil {
					rows = append(rows, file.row)
				}
			}
			if len(rows) == 0 {
				break
			}
			err := b.tx.Transaction(func(nested *gorm.DB) error {
				result := nested.Clauses(uniqueFileName).Create(rows)
				if result.Error == nil && result.RowsAffected < int64(len(rows)) {
					return errImportNameTaken
				}
				return result.Error
			})
			if err == nil {
				break
			}
			if !errors.Is(err, errImportNameTaken) {
				return fmt.Errorf("create imported Files failed, %w", err)
			}

			// The rolled back rows lose the IDs the statement gave some of them.
			for _, row := range rows {
				row.ID = 0
			}
			if err := b.rename(chunk, attempt > 0); err != nil {
				return err
			}
		}
		for _, file := range chunk {
			if file.into == nil {
				b.learn(file.row)
			}
		}
	}
	return nil
}

// rename resolves the Files of a rejected statement in order, each along the numbered names of the
// name its copy requests, against the stored entries and the names earlier Files of the statement
// took: the first candidate that is free or holds a regular File settles it, and any other entry is
// passed. A repeated admission therefore reaches the File the first one created.
func (b *archiveImportBatch) rename(files []*archiveImportFile, reread bool) error {
	// Read the entries holding the requested names.
	parents := make([]int64, 0, len(files))
	names := make([]string, 0, len(files))
	seen := make(map[int64]bool)
	for _, file := range files {
		file.into, file.row.Name = nil, file.name
		if parent := file.row.ParentID; !seen[parent] {
			seen[parent] = true
			parents = append(parents, parent)
		}
		names = append(names, file.name)
	}
	var held []*fileRow
	if err := b.tx.Select("id", "parent_id", "name", "kind").Where("parent_id IN ? AND name IN ?", parents, names).Find(&held).Error; err != nil {
		return fmt.Errorf("read colliding Library names failed, %w", err)
	}
	stored := make(map[int64]map[string]*fileRow, len(parents))
	for _, row := range held {
		if stored[row.ParentID] == nil {
			stored[row.ParentID] = make(map[string]*fileRow)
		}
		stored[row.ParentID][row.Name] = row
	}

	// Resolve each File; passing an entry reads all entries of its parent once per statement when this
	// batch does not hold them yet or a concurrent writer may have changed them.
	taken := make(map[int64]map[string]*fileRow, len(parents))
	fresh := make(map[int64]bool)
	collided := false
	for _, file := range files {
		parent := file.row.ParentID
		if taken[parent] == nil {
			taken[parent] = make(map[string]*fileRow)
		}
		holder := stored[parent][file.name]
		if holder == nil {
			holder = taken[parent][file.name]
		}
		if holder == nil {
			taken[parent][file.name] = file.row
			continue
		}
		collided = true
		if holder.Kind == entity.FileKind_FILE_KIND_REGULAR {
			file.into = holder
			continue
		}
		if !fresh[parent] && (b.names[parent] == nil || reread) {
			if err := b.readNames(parent); err != nil {
				return err
			}
		}
		fresh[parent] = true
		name, _ := entity.ResolveName(file.name, func(candidate string) (bool, error) {
			holder := taken[parent][candidate]
			if holder == nil {
				holder = b.names[parent][candidate]
			}
			if holder != nil && holder.Kind == entity.FileKind_FILE_KIND_REGULAR {
				file.into = holder
				return false, nil
			}
			return holder != nil, nil
		})
		if file.into == nil {
			file.row.Name = name
			taken[parent][name] = file.row
		}
	}
	if !collided {
		return fmt.Errorf("imported Files collide with no stored name")
	}
	return nil
}

// readNames reads every entry parentID holds.
func (b *archiveImportBatch) readNames(parentID int64) error {
	var stored []*fileRow
	if err := b.tx.Select("id", "parent_id", "name", "kind").Where("parent_id = ?", parentID).Find(&stored).Error; err != nil {
		return fmt.Errorf("read Library directory names failed, id=%d, %w", parentID, err)
	}
	b.names[parentID] = make(map[string]*fileRow, len(stored))
	for _, row := range stored {
		b.names[parentID][row.Name] = row
	}
	return nil
}

// learn records an entry this batch wrote under a parent whose entries it holds.
func (b *archiveImportBatch) learn(row *fileRow) {
	if names := b.names[row.ParentID]; names != nil {
		names[row.Name] = row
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
	// Independent Jobs allocate names concurrently; the naming attaches to a File without an original
	// at the path, joins a directory, or numbers past any other entry another Job or admission left.
	return createImportedFile(l.db.WithContext(ctx), path.Join("Unforged", "Archive", targetPath))
}
