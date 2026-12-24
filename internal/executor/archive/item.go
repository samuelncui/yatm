package archive

import "github.com/samuelncui/yatm/entity"

// batchSize bounds manifest pages read outside the copy pipeline.
const batchSize = 256

// Item is Archive's durable manifest row: a file to archive or, in a Job that closes a Media series, a
// parity shard to write. Physical Media sessions return facts to the runner and never read or mutate
// this table directly.
type Item struct {
	ID     int64             `gorm:"primaryKey"`
	Status entity.CopyStatus `gorm:"not null;index:idx_items_status_target,priority:1;index:idx_items_status_media,priority:1"`
	Size   int64             `gorm:"not null"`

	TargetPath string `gorm:"type:varchar(4096);not null;default:'';uniqueIndex:idx_items_target_path;index:idx_items_status_target,priority:2"`
	MediaPath  string `gorm:"type:varchar(4096);not null;default:'';index:idx_items_status_media,priority:2"`
	MediaID    *int64
	// Data is the file, nil for a parity shard.
	Data   *entity.ArchiveManifestFile `gorm:"type:blob"`
	Result *entity.ArchiveCopyResult   `gorm:"type:blob"`
	// ParityShard is nil for a file. Its row's TargetPath is a key that orders the shards by closing Media
	// and group, and its status goes from pending to submitted.
	ParityShard *entity.ArchiveParityShard `gorm:"type:blob"`
}

func (Item) TableName() string {
	return "items"
}

// expected states the item's frozen facts, with its size, as an ExpectedFile.
func (i *Item) expected() *entity.ExpectedFile { return i.Data.ExpectedFile(i.Size) }
