package archive

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
)

type Config struct {
	ID   int64                  `gorm:"primaryKey;autoIncrement:false;check:id = 1"`
	Spec *entity.ArchiveJobSpec `gorm:"type:blob;not null"`
	// CompanionPreview is the companion Preview Scan: its specification, the Job it created and why
	// creating it failed.
	CompanionPreview *entity.ArchiveCompanionPreview `gorm:"type:blob"`

	// Files a target Media count left out: content that already reached it, during preparation or
	// before a copy, and content the chosen Media already held.
	SkippedTargetReached  int64 `gorm:"not null;default:0"`
	SkippedAlreadyOnMedia int64 `gorm:"not null;default:0"`
}

func (Config) TableName() string {
	return "config"
}

func (a *jobArchiveRunner) config(ctx context.Context) (*Config, error) {
	config := new(Config)
	if err := a.db.WithContext(ctx).First(config, 1).Error; err != nil {
		return nil, fmt.Errorf("read Archive config failed, %w", err)
	}
	return config, nil
}
