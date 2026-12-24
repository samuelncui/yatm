package library

import (
	"context"
	"fmt"
	"path"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// FileLocation is the single current online original of an independently organized File.
type FileLocation struct {
	FileID     int64  `gorm:"primaryKey;autoIncrement:false" json:"file_id"`
	LocationID int64  `gorm:"not null;index:idx_file_locations_parent,priority:1;index:idx_file_locations_path,unique,priority:1" json:"location_id"`
	Path       string `gorm:"type:varchar(4096);not null;index:idx_file_locations_path,unique,priority:2" json:"path"`
	// ParentPath is derived from Path on save for the directory index; it is not exported.
	ParentPath string `gorm:"type:varchar(4096);index:idx_file_locations_parent,priority:2" json:"-"`
	Size       int64  `json:"size"`
	Mode       uint32 `json:"mode"`
	MtimeNS    int64  `json:"mtime_ns,string"`
	// Signature is empty until the content is read.
	Signature []byte `gorm:"type:varbinary(256);index:idx_file_locations_signature" json:"signature"`
}

func (p *FileLocation) BeforeSave(*gorm.DB) error {
	if p.FileID <= 0 || p.LocationID <= 0 {
		return fmt.Errorf("original requires a File and Location")
	}
	if err := entity.ValidateRelativePath(p.Path); err != nil {
		return err
	}
	p.ParentPath = originalParent(p.Path)
	p.Signature = nullableSignature(p.Signature)
	return nil
}

func originalParent(value string) string {
	parent := path.Dir(value)
	if parent == "." {
		return ""
	}
	return parent + "/"
}

func nullableSignature(value []byte) []byte {
	if len(value) == 0 {
		return nil
	}
	return value
}

func (l *Library) GetFileLocationAtPath(ctx context.Context, locationID int64, relative string) (*FileLocation, error) {
	var value FileLocation
	if err := l.readDB().WithContext(ctx).Where("location_id = ? AND path = ?", locationID, relative).Limit(1).Find(&value).Error; err != nil {
		return nil, fmt.Errorf("get original path owner failed, %w", err)
	}
	if value.FileID == 0 {
		return nil, nil
	}
	return &value, nil
}

// contentHash is the SHA-256 a version-1 signature names; nil for any other signature.
func contentHash(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}
