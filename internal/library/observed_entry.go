package library

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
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
	// Create only missing directory nodes and a new independently organized leaf.
	parentID := int64(0)
	parts := strings.Split(logicalPath, "/")
	for _, name := range parts[:len(parts)-1] {
		directory, err := importedFileNode(tx, parentID, name, true)
		if err != nil {
			return nil, err
		}
		parentID = directory.ID
	}
	file, err := importedFileNode(tx, parentID, parts[len(parts)-1], false)
	if err != nil {
		return nil, err
	}
	if err := createFileRow(tx, file); err != nil {
		return nil, err
	}
	return file, nil
}

func importedFileNode(tx *gorm.DB, parentID int64, name string, directory bool) (*File, error) {
	// Reject invalid names before resolving or creating any logical node.
	if !utf8.ValidString(name) {
		return nil, fmt.Errorf("imported original component is not valid UTF-8")
	}

	// Reuse a directory only; every colliding leaf receives the next numbered name.
	var reused *File
	candidate, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		stored, err := storedChild(tx, parentID, candidate)
		if err != nil || stored == nil {
			return false, err
		}
		if directory && stored.Kind == entity.FileKind_FILE_KIND_DIRECTORY {
			reused = stored.file()
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if reused != nil {
		return reused, nil
	}
	file := &File{ParentID: parentID, Name: candidate}
	if !directory {
		return file, nil
	}
	file.Kind = entity.FileKind_FILE_KIND_DIRECTORY
	file.Mode, file.ModTime = uint32(fs.ModeDir|0755), time.Now()
	if err := createFileRow(tx, file); err != nil {
		return nil, err
	}
	return file, nil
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
