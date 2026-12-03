package scan

import "github.com/samuelncui/yatm/entity"

type Config struct {
	ID                 int64                      `gorm:"primaryKey;autoIncrement:false;check:id = 1"`
	Spec               *entity.ScanJobSpec        `gorm:"type:blob;not null"`
	PreviewJobSettings *entity.PreviewJobSettings `gorm:"type:blob"`
	IndexedInput       bool
	// Media is the medium a Media Scan identified, written when it identifies it.
	Media *entity.ScanMedia `gorm:"type:blob"`
}

func (Config) TableName() string { return "config" }
