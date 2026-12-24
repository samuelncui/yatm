package library

import (
	"fmt"

	"github.com/samuelncui/yatm/entity"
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
