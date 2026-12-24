package library

import (
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// treePageSize bounds the rows one page of a tree holds in memory.
	treePageSize = 1000
	// treeDirectoryBatch bounds the directories whose children one statement reads.
	treeDirectoryBatch = 100
	// treeKnownDirectories bounds the directories a pathTree remembers from one call to the next.
	treeKnownDirectories = 10_000
)

// directoryMode is the mode of a directory row, which says only that it is a directory: the row holds no
// size and no times.
const directoryMode = uint32(fs.ModeDir)

// treeTable is a table whose rows are the files of an owner, a Media or a Location, with every directory
// above them. parent_id is the row of the directory above, 0 at the top, and name one path component. path is
// the whole path, which a directory's row ends with a slash; no index holds it, because PostgreSQL limits an
// index entry to less than a path may have. A row is therefore found from the top, directory by directory,
// through the unique index over the owner, parent_id, name and is_dir. A file and a directory may have one
// path: the record of a file that is gone stays beside the directory that took its place.
type treeTable struct {
	// name is the table, and owner its column with the ID of the Media or the Location.
	name, owner string
	// create writes rows of new directories to the table tx names and gives them their IDs.
	create func(tx *gorm.DB, owner int64, directories []*treeRow) error
}

// treeRow is what places a row in its tree.
type treeRow struct {
	ID       int64
	ParentID int64
	Name     string
	Path     string
	IsDir    bool
}

// placed is implemented by the rows of a treeTable.
type placed[T any] interface {
	*T
	treeRow() treeRow
}

// splitPlace divides the path of a file or a directory into the path of the directory above, which is empty
// at the top, and its name.
func splitPlace(path string) (directory, name string) {
	path = strings.TrimSuffix(path, "/")
	index := strings.LastIndexByte(path, '/')
	return path[:index+1], path[index+1:]
}

// isDirectoryPath reports whether path is that of a directory's row.
func isDirectoryPath(path string) bool { return strings.HasSuffix(path, "/") }

// pathTree finds and places the rows of one owner. It remembers directories it resolved, because consecutive
// files share them, so it belongs to one transaction, or to reads that can bear a directory being removed
// meanwhile.
//
// A directory row exists exactly while something is below it. A transaction that adds or removes rows
// therefore locks the row of the owner first, or is exclusive: otherwise it could remove a directory as empty
// while another one adds a row below it.
type pathTree struct {
	db    *gorm.DB
	table *treeTable
	owner int64
	// directories are the IDs of the directories the latest calls resolved, by path; the top is 0.
	directories map[string]int64
}

// lockRow reads the row of a Media or a Location for a transaction that changes its tree, or the series facts
// in a Media's profile, and keeps other such transactions waiting until this one ends. A transaction takes it
// before it touches a row of the tree, and takes the rows of two Locations in the order of their IDs.
// SQLite, which has one writer, needs no lock.
func lockRow(tx *gorm.DB) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate})
}

func newPathTree(db *gorm.DB, table *treeTable, owner int64) *pathTree {
	return &pathTree{db: db, table: table, owner: owner, directories: map[string]int64{"": 0}}
}

// place returns the parent_id and name of path, whose directory is resolved. It is the only place that
// derives them, so that they always agree with the path.
func (t *pathTree) place(path string) (parentID int64, name string) {
	directory, name := splitPlace(path)
	return t.directories[directory], name
}

// ensure resolves the directory of each of paths and creates the ones without a row.
func (t *pathTree) ensure(paths []string) error { return t.resolve(paths, true) }

// resolve finds the directory of each of paths, one level after the other from the top. A directory without
// a row is created, or left out together with everything below it.
func (t *pathTree) resolve(paths []string, create bool) error {
	if len(t.directories) > treeKnownDirectories {
		t.directories = map[string]int64{"": 0}
	}

	// Collect the unknown directories by depth; consecutive files share most of them.
	var levels [][]string
	seen := make(map[string]bool)
	for _, path := range paths {
		directory, _ := splitPlace(path)
		for !seen[directory] {
			if _, known := t.directories[directory]; known {
				break
			}
			seen[directory] = true
			depth := strings.Count(directory, "/") - 1
			for len(levels) <= depth {
				levels = append(levels, nil)
			}
			levels[depth] = append(levels[depth], directory)
			directory, _ = splitPlace(directory)
		}
	}

	// Nothing is stored below a directory that this call creates.
	created := make(map[int64]bool)
	for _, level := range levels {
		var stored []string
		for _, path := range level {
			directory, _ := splitPlace(path)
			if parentID, known := t.directories[directory]; known && !created[parentID] {
				stored = append(stored, path)
			}
		}
		if err := t.findDirectories(stored); err != nil {
			return err
		}
		if !create {
			continue
		}

		// Create the missing directories of this level before the next one refers to them.
		var missing []*treeRow
		for _, path := range level {
			if _, known := t.directories[path]; known {
				continue
			}
			parentID, name := t.place(path)
			missing = append(missing, &treeRow{ParentID: parentID, Name: name, Path: path, IsDir: true})
		}
		if len(missing) == 0 {
			continue
		}
		if err := t.table.create(t.db.Table(t.table.name), t.owner, missing); err != nil {
			return fmt.Errorf("create directories failed, %s=%d, %w", t.table.owner, t.owner, err)
		}
		for _, directory := range missing {
			t.directories[directory.Path], created[directory.ID] = directory.ID, true
		}
	}
	return nil
}

// findDirectories keeps the IDs of those directories of one level that have a row.
func (t *pathTree) findDirectories(paths []string) error {
	// The index holds every column this reads.
	type place struct {
		parentID int64
		name     string
	}
	asked := make(map[place]string, len(paths))
	ids, names := make([]int64, 0, len(paths)), make([]string, 0, len(paths))
	for _, path := range paths {
		parentID, name := t.place(path)
		asked[place{parentID, name}] = path
		ids, names = append(ids, parentID), append(names, name)
	}
	for source := range resource.Pairs(t.db, t.owner, ids, names) {
		var found []treeRow
		if err := t.db.Table(t.table.name).Raw("SELECT entry.id, entry.parent_id, entry.name FROM ? CROSS JOIN "+t.table.name+" AS entry WHERE entry."+
			t.table.owner+" = pairs.owner AND entry.parent_id = pairs.id AND entry.name = pairs.name AND entry.is_dir = ?", source, true).
			Find(&found).Error; err != nil {
			return fmt.Errorf("find directories failed, %s=%d, %w", t.table.owner, t.owner, err)
		}
		for _, directory := range found {
			t.directories[asked[place{directory.ParentID, directory.Name}]] = directory.ID
		}
	}
	return nil
}

// entriesAt reads columns of the files at paths and, if directories is set, of the directories there too; a path
// may be both. One without a row is left out.
func entriesAt[T any](t *pathTree, columns string, paths []string, directories bool) ([]*T, error) {
	// Below a directory without a row there is nothing to find.
	if err := t.resolve(paths, false); err != nil {
		return nil, err
	}
	ids, names := make([]int64, 0, len(paths)), make([]string, 0, len(paths))
	for _, path := range paths {
		directory, name := splitPlace(path)
		if parentID, known := t.directories[directory]; known {
			ids, names = append(ids, parentID), append(names, name)
		}
	}

	kinds := []bool{false}
	if directories {
		kinds = append(kinds, true)
	}
	var entries []*T
	for source := range resource.Pairs(t.db, t.owner, ids, names) {
		var page []*T
		if err := t.db.Table(t.table.name).Raw("SELECT "+columns+" FROM ? CROSS JOIN "+t.table.name+" AS entry WHERE entry."+
			t.table.owner+" = pairs.owner AND entry.parent_id = pairs.id AND entry.name = pairs.name AND entry.is_dir IN ?",
			source, kinds).Find(&page).Error; err != nil {
			return nil, fmt.Errorf("read rows by path failed, %s=%d, %w", t.table.owner, t.owner, err)
		}
		entries = append(entries, page...)
	}
	return entries, nil
}

// directoryAt returns the ID of the directory at path, with or without its slash; an empty path is the top.
func (t *pathTree) directoryAt(path string) (id int64, found bool, err error) {
	// The directory of anything in it is the one asked for.
	directory := strings.TrimSuffix(path, "/") + "/"
	if directory == "/" {
		return 0, true, nil
	}
	if err := t.resolve([]string{directory + "entry"}, false); err != nil {
		return 0, false, err
	}
	id, found = t.directories[directory]
	return id, found, nil
}

// cursor returns the place that filesAfter goes on behind: that of the file at path, which itself may be gone,
// or the start for an empty path.
func (t *pathTree) cursor(path string) (treeRow, error) {
	if path == "" {
		return treeRow{}, nil
	}
	directory, name := splitPlace(path)
	parentID, found, err := t.directoryAt(directory)
	if err != nil {
		return treeRow{}, err
	}
	if !found {
		return treeRow{}, fmt.Errorf("%w, the directory of the last file is gone, path=%q", ErrInvalidPage, path)
	}
	return treeRow{ParentID: parentID, Name: name}, nil
}

// filesAfter reads one page of an owner's files, by directory ID and name, after the place of a file or from
// the start. Conditions can narrow the page.
func filesAfter[T any](t *pathTree, after treeRow, limit int, conditions ...func(*gorm.DB) *gorm.DB) ([]*T, error) {
	files := make([]*T, 0, limit)
	if err := t.db.Table(t.table.name).Scopes(conditions...).Where(t.table.owner+" = ? AND is_dir = ?", t.owner, false).
		Where("(parent_id, name) > (?, ?)", after.ParentID, after.Name).Order("parent_id, name").Limit(limit).Find(&files).Error; err != nil {
		return nil, fmt.Errorf("list files failed, %s=%d parent_id=%d after=%q, %w", t.table.owner, t.owner, after.ParentID, after.Name, err)
	}
	return files, nil
}

// walkBelow yields the files below a directory in bounded pages, those of one directory together and by
// name. It leaves out a directory, with everything below it, that skip names.
func walkBelow[T any, P placed[T]](t *pathTree, directory int64, skip func(P) bool, yield func([]P) error) error {
	// Taking the latest directories first keeps the list of waiting ones short.
	waiting := []int64{directory}
	for len(waiting) > 0 {
		start := max(0, len(waiting)-treeDirectoryBatch)
		batch := slices.Sorted(slices.Values(waiting[start:]))
		waiting = waiting[:start]

		var last treeRow
		for len(batch) > 0 {
			page, err := childrenOf[T, P](t, batch, last)
			if err != nil {
				return err
			}

			// Set the directories of the page aside and hand on its files.
			files := make([]P, 0, len(page))
			for _, child := range page {
				last = child.treeRow()
				if !last.IsDir {
					files = append(files, child)
				} else if skip == nil || !skip(child) {
					waiting = append(waiting, last.ID)
				}
			}
			if len(files) > 0 {
				if err := yield(files); err != nil {
					return err
				}
			}
			if len(page) < treePageSize {
				break
			}

			// A full page ends within a directory. The rest of it is read alone, in the order of the index: a
			// page over several directories can make PostgreSQL sort all that is left of them.
			index, _ := slices.BinarySearch(batch, last.ParentID)
			waiting = append(waiting, batch[index+1:]...)
			batch = batch[index : index+1]
		}
	}
	return nil
}

// childrenOf reads one page of the children of directories, by directory and name. After a child, it goes on
// behind it, in the one directory given.
func childrenOf[T any, P placed[T]](t *pathTree, directories []int64, after treeRow) ([]P, error) {
	query := t.db.Table(t.table.name).Where(t.table.owner+" = ? AND parent_id IN ?", t.owner, directories)
	if after.ID != 0 {
		query = query.Where("(name, is_dir) > (?, ?)", after.Name, after.IsDir)
	}
	var children []P
	if err := query.Order("parent_id, name, is_dir").Limit(treePageSize).Find(&children).Error; err != nil {
		return nil, fmt.Errorf("list directories failed, %s=%d first=%d, %w", t.table.owner, t.owner, directories[0], err)
	}
	return children, nil
}

// awaitPlace returns the place of a file while its table is imported. The files are written first, with the IDs
// they bring, because a directory can only take an ID behind all of these; until placeFiles, each file has a
// parent_id that no other row has.
func awaitPlace(id int64, path string) (parentID int64, name string) {
	_, name = splitPlace(path)
	return -id, name
}

// placeFiles creates the directories above the files that await their place and puts the files below them.
func (table *treeTable) placeFiles(tx *gorm.DB) error {
	type awaiting struct {
		ID, Owner int64
		Path      string
	}
	var tree *pathTree
	var after int64
	for {
		// Files mostly have IDs in the order they were published, which keeps those of a directory together.
		var files []awaiting
		if err := tx.Table(table.name).Select("id, "+table.owner+" AS owner, path").Where("id > ? AND parent_id < 0", after).
			Order("id").Limit(treePageSize).Scan(&files).Error; err != nil {
			return fmt.Errorf("read imported paths failed, table=%s, %w", table.name, err)
		}
		if len(files) == 0 {
			return nil
		}
		after = files[len(files)-1].ID

		for len(files) > 0 {
			// Create the directories of the files that belong to one owner.
			if tree == nil || tree.owner != files[0].Owner {
				tree = newPathTree(tx, table, files[0].Owner)
			}
			var paths []string
			for _, file := range files {
				if file.Owner != tree.owner {
					break
				}
				paths = append(paths, file.Path)
			}
			if err := tree.ensure(paths); err != nil {
				return err
			}

			// Put the files of each directory below it; their name is already in place.
			directories := make(map[int64][]int64)
			for _, file := range files[:len(paths)] {
				parentID, _ := tree.place(file.Path)
				directories[parentID] = append(directories[parentID], file.ID)
			}
			for _, parentID := range slices.Sorted(maps.Keys(directories)) {
				if err := tx.Table(table.name).Where("id IN ?", directories[parentID]).UpdateColumn("parent_id", parentID).Error; err != nil {
					return fmt.Errorf("place imported files failed, %s=%d parent_id=%d, %w", table.owner, tree.owner, parentID, err)
				}
			}
			files = files[len(paths):]
		}
	}
}

// removeEmpty deletes each of directories that nothing is below any more, then the directories above that
// this leaves empty, and returns how many it deleted. It is the last change of its transaction to a tree,
// since a pathTree may still know a directory it deletes.
func (table *treeTable) removeEmpty(tx *gorm.DB, directories []int64) (int64, error) {
	var removed int64
	for len(directories) > 0 {
		slices.Sort(directories)
		var above []int64
		for chunk := range slices.Chunk(slices.Compact(directories), treePageSize) {
			var empty []treeRow
			child := tx.Table(table.name + " AS child").Select("1").
				Where("child." + table.owner + " = " + table.name + "." + table.owner + " AND child.parent_id = " + table.name + ".id")
			if err := tx.Table(table.name).Select("id", "parent_id").Where("id IN ? AND is_dir = ?", chunk, true).
				Where("NOT EXISTS (?)", child).Find(&empty).Error; err != nil {
				return 0, fmt.Errorf("find empty directories failed, table=%s, %w", table.name, err)
			}
			if len(empty) == 0 {
				continue
			}
			ids := make([]int64, 0, len(empty))
			for _, directory := range empty {
				ids, above = append(ids, directory.ID), append(above, directory.ParentID)
			}
			if err := tx.Table(table.name).Where("id IN ?", ids).Delete(&treeRow{}).Error; err != nil {
				return 0, fmt.Errorf("delete empty directories failed, table=%s, %w", table.name, err)
			}
			removed += int64(len(ids))
		}
		directories = above
	}
	return removed, nil
}
