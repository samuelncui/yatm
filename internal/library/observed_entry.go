package library

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"time"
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

func createImportedFile(tx *gorm.DB, logicalPath string) (*File, error) {
	// Create only missing directory nodes, then the leaf, which may attach to a File at its path.
	parentID := int64(0)
	parts := strings.Split(logicalPath, "/")
	for _, name := range parts[:len(parts)-1] {
		directory, err := importedFileNode(tx, parentID, name, true)
		if err != nil {
			return nil, err
		}
		parentID = directory.ID
	}
	return importedFileNode(tx, parentID, parts[len(parts)-1], false)
}

// importedFileNode creates a directory or leaf under parentID, or reuses an entry along the numbered
// names of name: a directory joins the first directory, and a leaf attaches to the first regular
// File that nothing binds to a live entry yet, so a repeat reaches the File the first one created.
// Independent Jobs allocate names concurrently, so the unique parent/name index decides: when it
// rejects a name, the entry holding it is read, and an entry the node cannot reuse makes it try the
// next numbered name. A directory component usually exists already, so it is read before inserting.
func importedFileNode(tx *gorm.DB, parentID int64, name string, directory bool) (*File, error) {
	// Reject invalid names before resolving or creating any logical node.
	if !utf8.ValidString(name) {
		return nil, fmt.Errorf("imported original component is not valid UTF-8")
	}
	file := &File{ParentID: parentID}
	if directory {
		file.Kind = entity.FileKind_FILE_KIND_DIRECTORY
		file.Mode, file.ModTime = uint32(fs.ModeDir|0755), time.Now()
	}

	// Resolve the name, reusing the entry holding it when the node may.
	var reused *File
	join := func(held *fileRow, err error) (bool, error) {
		if err != nil || held == nil || held.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
			return err == nil, err
		}
		reused = held.file()
		return false, nil
	}
	attach := func(held *fileRow, err error) (bool, error) {
		if err != nil || held == nil || held.Kind != entity.FileKind_FILE_KIND_REGULAR {
			return err == nil, err
		}
		if bound, err := boundToEntry(tx, held.ID); err != nil || bound {
			return err == nil, err
		}
		reused = held.file()
		return false, nil
	}
	_, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		if directory {
			if held, err := storedChild(tx, parentID, candidate); err != nil || held != nil {
				return join(held, err)
			}
		}
		file.Name = candidate
		err := createFileRow(resource.ExpectUniqueViolation(tx), file)
		if err == nil || !resource.UniqueViolation(err) {
			return false, err
		}
		if directory {
			return join(storedChild(tx, parentID, candidate))
		}
		return attach(storedChild(tx, parentID, candidate))
	})
	if err != nil {
		return nil, err
	}
	if reused != nil {
		return reused, nil
	}
	return file, nil
}

// boundToEntry reports whether a File has an original, or tracking evidence through which matching
// may still assign it to an observed entry; a new original must not attach to such a File, or the
// matched entry would later move its original away.
func boundToEntry(tx *gorm.DB, fileID int64) (bool, error) {
	var bound bool
	err := tx.Raw("SELECT EXISTS (?) OR EXISTS (?)",
		tx.Model(&FileLocation{}).Select("1").Where("file_id = ?", fileID),
		tx.Model(&FileTrackingKey{}).Select("1").Where("file_id = ?", fileID)).Scan(&bound).Error
	if err != nil {
		return false, fmt.Errorf("read File associations failed, id=%d, %w", fileID, err)
	}
	return bound, nil
}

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
