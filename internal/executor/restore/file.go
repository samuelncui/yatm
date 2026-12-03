package restore

import "github.com/samuelncui/yatm/entity"

// signatureHash is the SHA-256 a version-1 signature names; nil for any other signature.
func signatureHash(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}

// File freezes one selected version and its final output.
// It reserves an item's final path across indexing and transfer retries.
type File struct {
	// Entry: the output path and the Library File it restores.
	ItemID           int64  `gorm:"primaryKey;autoIncrement:false"`
	Path             string `gorm:"not null;uniqueIndex:idx_restore_file_path,where:path <> ''"`
	FileID           int64  `gorm:"index"`
	Size             int64  // content bytes of the selected version; summed for progress
	LastArchivedAtNS *int64 `json:"last_archived_at_ns,string,omitempty"`

	// Selected version: frozen when the Job is created.
	Selected *entity.RestoreSelected `gorm:"type:blob"`

	// Output stage: how far the output got, and the Media its bytes came from.
	OutputStage       entity.RestoreOutputStage
	OutputReadMediaID int64

	// Result: the three flags are counted by SQL.
	ResultCompleted bool
	ResultDamaged   bool
	ResultLinked    bool
	ResultDetail    *entity.RestoreResultDetail `gorm:"type:blob"`
}

func (File) TableName() string { return "files" }

// staged reports whether complete bytes are recorded for the output.
func (f *File) staged() bool {
	return f.OutputStage >= entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY
}
