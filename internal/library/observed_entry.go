package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// ObservedEntry is what one read saw for one entry of a Location, whether or not a File matched it.
// It is the input a Scan publishes and the before/after facts of a Scan result, not a stored
// entity: a recorded entry is a FileLocation, and a listed one is an entity.LocationEntry.
type ObservedEntry struct {
	Path         string
	IsDir        bool
	FileID       int64
	Size         int64
	Mode         uint32
	MtimeNS      int64
	Signature    []byte
	TrackingKeys []*FileTrackingKey
}

// Observation states a recorded association as the observation it was published from.
func (p *FileLocation) Observation() *entity.ObservedEntry {
	return &entity.ObservedEntry{Path: p.Path, FileId: p.FileID, SizeBytes: p.Size, Mode: p.Mode,
		MtimeNs: p.MtimeNS, Signature: p.Signature}
}

// ObservationManifest supplies a complete validated observation in strict physical path order.
type ObservationManifest func(context.Context, func(*ObservedEntry) error) error

// fileImport gives each imported logical path its File within one transaction and must not outlive it.
type fileImport struct {
	tx *gorm.DB
	// directories are the IDs resolved for directory paths, so the files of one directory resolve it once.
	directories map[string]int64
	// given are the Files returned so far, which no other path attaches to.
	given map[int64]bool
}

func newFileImport(tx *gorm.DB) *fileImport {
	return &fileImport{tx: tx, directories: map[string]int64{"": 0}, given: map[int64]bool{}}
}

// files returns the File of each path. It creates missing directories, and the File at the first of the numbered
// names of a path at which attach finds or creates one, so a repeat reaches the File the first one created.
func (i *fileImport) files(paths []string) (map[string]*File, error) {
	parents, names := make([]int64, 0, len(paths)), make([]string, 0, len(paths))
	for _, path := range paths {
		directory, name := splitPlace(path)
		parentID, err := i.directory(directory)
		if err != nil {
			return nil, err
		}
		parents, names = append(parents, parentID), append(names, name)
	}
	attached, err := i.attach(parents, names)
	if err != nil {
		return nil, err
	}
	files := make(map[string]*File, len(paths))
	for index, path := range paths {
		if files[path] = attached[index]; files[path] != nil {
			continue
		}
		if _, _, err := entity.ResolveNameFrom(names[index], 1, func(candidate string) (bool, error) {
			numbered, err := i.attach(parents[index:index+1], []string{candidate})
			if err != nil {
				return false, err
			}
			files[path] = numbered[0]
			return numbered[0] == nil, nil
		}); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// attach creates the Files missing at the places (parents[i], names[i]) and returns the File at each place, or nil
// for one that another entry holds. That is a directory, a File given to another path, and a File with an original
// or with tracking evidence, through which matching may still assign it to an observed entry; a new original must
// not attach to such a File, or the matched entry would later move its original away.
func (i *fileImport) attach(parents []int64, names []string) ([]*File, error) {
	type place struct {
		parentID int64
		name     string
	}
	rows := make([]*fileRow, 0, len(names))
	for index, name := range names {
		if !utf8.ValidString(name) {
			return nil, errImportedName
		}
		rows = append(rows, fileRowFromFile(&File{ParentID: parents[index], Name: name}))
	}

	// Independent Jobs allocate names concurrently, so the unique parent/name index decides, and what stands at
	// each place is read afterwards.
	if err := i.tx.Clauses(uniqueFileName).CreateInBatches(rows, positionBatchSize).Error; err != nil {
		return nil, fmt.Errorf("create imported Files failed, %w", err)
	}
	free, ids := make(map[place]*File, len(names)), make([]int64, 0, len(names))
	for source := range resource.Pairs(i.tx, 0, parents, names) {
		var held []*fileRow
		if err := i.tx.Raw("SELECT files.* FROM ? CROSS JOIN files WHERE files.parent_id = pairs.id AND files.name = pairs.name", source).Scan(&held).Error; err != nil {
			return nil, fmt.Errorf("read imported Files failed, %w", err)
		}
		for _, row := range held {
			if row.Kind == entity.FileKind_FILE_KIND_REGULAR {
				free[place{row.ParentID, row.Name}], ids = row.file(), append(ids, row.ID)
			}
		}
	}

	// A query of its own takes half as long as conditions on the one above.
	bound := make(map[int64]bool)
	for chunk := range slices.Chunk(ids, positionBatchSize) {
		var held []int64
		if err := i.tx.Raw("SELECT file_id FROM file_locations WHERE file_id IN ? UNION SELECT file_id FROM file_tracking_keys WHERE file_id IN ?", chunk, chunk).Scan(&held).Error; err != nil {
			return nil, fmt.Errorf("read File associations failed, %w", err)
		}
		for _, id := range held {
			bound[id] = true
		}
	}
	files := make([]*File, len(names))
	for index, name := range names {
		if file := free[place{parents[index], name}]; file != nil && !bound[file.ID] && !i.given[file.ID] {
			files[index], i.given[file.ID] = file, true
		}
	}
	return files, nil
}

// directory returns the ID of the directory at path, which ends with a slash unless it is the top. Each component
// joins the first directory along its numbered names, or is created there. It usually exists already, so it is
// read before inserting; one that another Job creates meanwhile is read again.
func (i *fileImport) directory(path string) (int64, error) {
	if id, known := i.directories[path]; known {
		return id, nil
	}
	above, name := splitPlace(path)
	parentID, err := i.directory(above)
	if err != nil {
		return 0, err
	}
	if !utf8.ValidString(name) {
		return 0, errImportedName
	}
	directory := &File{ParentID: parentID, Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	if _, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		held, err := storedChild(i.tx, parentID, candidate)
		if err != nil {
			return false, err
		}
		if held == nil {
			directory.Name = candidate
			if created, err := insertFileRow(i.tx, directory); err != nil || created {
				return false, err
			}
			if held, err = storedChild(i.tx, parentID, candidate); err != nil {
				return false, err
			}
		}
		if held == nil || held.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
			return true, nil
		}
		directory.ID = held.ID
		return false, nil
	}); err != nil {
		return 0, err
	}
	i.directories[path] = directory.ID
	return directory.ID, nil
}

var errImportedName = errors.New("imported original component is not valid UTF-8")

// storedChild returns the row holding name under parentID, or nil.
func storedChild(tx *gorm.DB, parentID int64, name string) (*fileRow, error) {
	var stored fileRow
	if err := tx.Where("parent_id = ? AND name = ?", parentID, name).Find(&stored).Error; err != nil {
		return nil, err
	}
	if stored.ID == 0 {
		return nil, nil
	}
	return &stored, nil
}
