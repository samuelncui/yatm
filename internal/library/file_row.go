package library

import (
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// fileRow is the persisted File identity. File adds read-only presentation facts for callers.
type fileRow struct {
	ID       int64 `gorm:"primaryKey;autoIncrement"`
	ParentID int64 `gorm:"index:idx_files_parent_name,unique"`

	Name        string          `gorm:"type:varchar(256);index:idx_files_parent_name,unique;index:idx_files_search_name"`
	Kind        entity.FileKind `gorm:"not null"`
	UpdatedAtNS int64           `gorm:"autoUpdateTime:nano"`
	Note        string          `gorm:"type:varchar(4096);not null;default:''"`
}

func (*fileRow) TableName() string { return "files" }

// errReservedTrashName reports an ordinary entry at the Library root named like the Trash.
var errReservedTrashName = fmt.Errorf("the Library root name %q is reserved for Trash; rename the entry first", TrashName)

// checkRowName validates a File name and keeps the Trash name unique to the Trash record.
func (row *fileRow) checkRowName() error {
	if err := entity.ValidatePathComponent(row.Name); err != nil {
		return fmt.Errorf("invalid File name, %w", err)
	}
	if row.ParentID == 0 && row.Name == TrashName && row.ID != TrashFileID {
		return errReservedTrashName
	}
	return nil
}

func (row *fileRow) BeforeCreate(*gorm.DB) error { return row.checkRowName() }

func (row *fileRow) BeforeUpdate(tx *gorm.DB) error {
	// Only full-row saves persist a name; column updates of other fields carry none.
	if _, full := tx.Statement.Dest.(*fileRow); !full {
		return nil
	}
	return row.checkRowName()
}

func fileRowFromFile(file *File) *fileRow {
	kind := file.Kind
	if kind == entity.FileKind_FILE_KIND_UNSPECIFIED {
		kind = entity.FileKind_FILE_KIND_REGULAR
	}
	return &fileRow{ID: file.ID, ParentID: file.ParentID, Name: file.Name, Kind: kind,
		UpdatedAtNS: file.UpdatedAtNS, Note: file.Note}
}

func (row *fileRow) file() *File {
	return &File{ID: row.ID, ParentID: row.ParentID, Name: row.Name, Kind: row.Kind,
		UpdatedAtNS: row.UpdatedAtNS, Note: row.Note}
}

func (row *fileRow) apply(file *File) {
	file.ID, file.ParentID, file.Name, file.Kind = row.ID, row.ParentID, row.Name, row.Kind
	file.UpdatedAtNS, file.Note = row.UpdatedAtNS, row.Note
}

func fileViews(rows []*fileRow) []*File {
	files := make([]*File, 0, len(rows))
	for _, row := range rows {
		files = append(files, row.file())
	}
	return files
}

func createFileRow(tx *gorm.DB, file *File) error {
	row := fileRowFromFile(file)
	if err := tx.Create(row).Error; err != nil {
		return err
	}
	row.apply(file)
	return nil
}

// createNumberedFiles inserts Files, each under the first of its numbered names that neither a stored File nor one
// before it holds. The first two names of all of them are looked up together, any further one by itself.
func createNumberedFiles(tx *gorm.DB, files []*File) error {
	type place struct {
		parentID int64
		name     string
	}
	taken := make(map[place]bool) // of the names looked up
	lookUp := func(parents []int64, names []string) error {
		for index, name := range names {
			if at := (place{parents[index], name}); !taken[at] {
				taken[at] = false
			}
		}
		for source := range resource.Pairs(tx, 0, parents, names) {
			var stored []*fileRow
			if err := tx.Raw("SELECT files.parent_id, files.name FROM ? CROSS JOIN files WHERE files.parent_id = pairs.id AND files.name = pairs.name", source).Scan(&stored).Error; err != nil {
				return fmt.Errorf("read File names failed, %w", err)
			}
			for _, row := range stored {
				taken[place{row.ParentID, row.Name}] = true
			}
		}
		return nil
	}
	for number := range 2 {
		parents, names := make([]int64, 0, len(files)), make([]string, 0, len(files))
		for _, file := range files {
			parents, names = append(parents, file.ParentID), append(names, entity.NumberedName(file.Name, number))
		}
		if err := lookUp(parents, names); err != nil {
			return err
		}
	}

	rows := make([]*fileRow, 0, len(files))
	for _, file := range files {
		name, err := entity.ResolveName(file.Name, func(candidate string) (bool, error) {
			at := place{file.ParentID, candidate}
			if _, known := taken[at]; !known {
				if err := lookUp([]int64{at.parentID}, []string{at.name}); err != nil {
					return false, err
				}
			}
			return taken[at], nil
		})
		if err != nil {
			return err
		}
		file.Name, taken[place{file.ParentID, name}] = name, true
		rows = append(rows, fileRowFromFile(file))
	}
	if err := tx.CreateInBatches(rows, positionBatchSize).Error; err != nil {
		return fmt.Errorf("create Files failed, %w", err)
	}
	for index, row := range rows {
		row.apply(files[index])
	}
	return nil
}

// uniqueFileName skips the insert of a File whose parent already holds its name. A statement that fails on
// the unique index would leave a transaction of some dialects unable to run anything else.
var uniqueFileName = clause.OnConflict{Columns: []clause.Column{{Name: "parent_id"}, {Name: "name"}}, DoNothing: true}

// insertFileRow creates file unless its parent already holds its name, and reports whether it did.
func insertFileRow(tx *gorm.DB, file *File) (bool, error) {
	row := fileRowFromFile(file)
	result := tx.Clauses(uniqueFileName).Create(row)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	row.apply(file)
	return true, nil
}

func saveFileRow(tx *gorm.DB, file *File) error {
	row := fileRowFromFile(file)
	if err := tx.Save(row).Error; err != nil {
		return err
	}
	row.apply(file)
	return nil
}
