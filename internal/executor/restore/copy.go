package restore

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/media"
)

// Media is one Media the Restore Job may read, frozen from the Library when the Job is created.
type Media struct {
	ID       int64 `gorm:"primaryKey;autoIncrement:false"` // the Library Media ID
	Identity string
	Profile  *entity.MediaProfile `gorm:"type:blob"`
}

func (Media) TableName() string { return "media" }

// Copy is one persisted physical candidate in the Restore Job bundle: a copy, or what one Media adds to
// the rebuild of a copy. All candidates of an item share its status.
type Copy struct {
	ID     int64 `gorm:"primaryKey;index:idx_copies_media_status_order,priority:5;index:idx_copies_media_order,priority:2"`
	ItemID int64 `gorm:"not null;uniqueIndex:idx_copies_item_media,priority:1;index:idx_copies_item_status,priority:1"`
	// MediaID is 0 for the one candidate of an item that needs no Media.
	MediaID int64             `gorm:"not null;uniqueIndex:idx_copies_item_media,priority:2;index:idx_copies_media_status_order,priority:1;index:idx_copies_media_order,priority:1"`
	Status  entity.CopyStatus `gorm:"not null;index:idx_copies_status;index:idx_copies_item_status,priority:2;index:idx_copies_media_status_order,priority:2"`

	// Rebuild marks the sources of the file's rebuild on this Media, and Held those that its intermediate
	// result holds, for which the Media is not needed any more.
	Rebuild bool `gorm:"not null;default:false;uniqueIndex:idx_copies_item_media,priority:3"`
	Held    bool `gorm:"not null;default:false"`
	// Failed marks a copy that is known not to be usable: its last read in this Job failed, its Media was
	// marked lost since, or it was selected although its recorded health is bad.
	Failed bool `gorm:"not null;default:false"`

	// Placement: the derived order key and the path page the read in physical order.
	PlacementOrder  []byte                       `gorm:"type:blob;not null;default:(X'');index:idx_copies_media_status_order,priority:3"`
	PlacementPath   string                       `gorm:"type:text;not null;index:idx_copies_media_status_order,priority:4"`
	PlacementDetail *entity.RestoreCopyPlacement `gorm:"type:blob"`

	// Health: only the pending publication is found by SQL.
	HealthPending bool                      `gorm:"not null;default:false"`
	HealthDetail  *entity.RestoreCopyHealth `gorm:"type:blob"`
}

func (Copy) TableName() string {
	return "copies"
}

// copyCandidate joins one physical copy row with the selected File facts needed at runtime.
// It is assembled explicitly and is never passed to GORM.
type copyCandidate struct {
	ID              int64
	ItemID          int64
	MediaID         int64
	MediaPath       string
	StorageOrder    []byte
	StorageMetadata *entity.StorageMetadata
	StoredSize      *int64

	FileID        int64
	FileVersionID int64
	Signature     []byte
	Size          int64
	Mode          uint32
	MtimeNS       int64 `json:"mtime_ns,string"`
	TargetPath    string
	// originalAtTarget tells whether a Library original owned TargetPath when the candidate was taken.
	originalAtTarget bool

	// file is the selected File's row as the candidate's page read it.
	file *File

	// rebuild is how the stored bytes are made, for a candidate that is not a copy.
	rebuild *entity.RestoreRebuild
}

// readRequest names the copy's place on its Media as the row froze it.
func (c *copyCandidate) readRequest() media.ReadRequest {
	return media.ReadRequest{Path: c.MediaPath, Storage: &entity.StoragePosition{Order: c.StorageOrder, Metadata: c.StorageMetadata},
		StoredSize: c.StoredSize}
}
