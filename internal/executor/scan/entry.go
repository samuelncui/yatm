package scan

import (
	"context"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor/observation"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

const batchSize = 256

// readColumns is what a content read fills and failedReadColumns what one that failed also records. Each
// save names its own columns, so that it neither returns another writer's column to what was loaded nor
// rewrites the indexes of unchanged ones.
var (
	readColumns       = []string{"observed_signature", "observed_size", "observed_unread", "observed_detail"}
	failedReadColumns = append(slices.Clip(readColumns), "matched_finding")
)

// saveEntries writes the named columns of stored entries.
func (r *runner) saveEntries(ctx context.Context, rows []*Entry, columns ...string) error {
	return resource.UpdateRows(r.db.WithContext(ctx), rows, "id", columns...)
}

// Entry is the single durable manifest for inventory, original, preview and check work. Its columns
// form groups with separate writers: the read writes the observed group, the comparison the matched
// group and Preview its error, because Preview can run while the comparison does. The comparison
// also rewrites the observed signature, size, stored size and detail of a compressed copy read as
// is, so the entry describes the recorded copy; Preview never writes those columns.
type Entry struct {
	// Entry: one file of the source. LocationID is 0 in a Media Scan.
	ID         int64  `gorm:"primaryKey"`
	LocationID int64  `gorm:"not null;uniqueIndex:idx_entries_path,priority:1"`
	Path       string `gorm:"not null;uniqueIndex:idx_entries_path,priority:2"`
	// Observed: what enumeration and the read found on the source.
	ObservedSignature []byte `gorm:"type:varbinary(256);index"`
	// ObservedSize is the content bytes, summed for progress.
	ObservedSize int64
	// ObservedStoredSize is the bytes the copy occupies on Media when YATM compressed it, and of every tar
	// copy; nil when the copy occupies its size.
	ObservedStoredSize *int64
	// ObservedUnread is set while the content has not been read.
	ObservedUnread bool `gorm:"index"`
	// ObservedOrder is the placement's order key on Media.
	ObservedOrder  []byte                     `gorm:"type:blob;index"`
	ObservedNative observation.Evidence       `gorm:"embedded;embeddedPrefix:observed_native_"`
	ObservedDetail *entity.ScanObservedDetail `gorm:"type:blob"`
	// Matched: the comparison with the Library after the read.
	MatchedFileID  int64                     `gorm:"index"`
	MatchedChange  entity.ScanChange         `gorm:"index"`
	MatchedFinding entity.ScanFinding        `gorm:"index"`
	MatchedDetail  *entity.ScanMatchedDetail `gorm:"type:blob"`
	// Published: what this entry changed in the Library and its Preview.
	Published bool
	// PreviewError is why this entry has no Preview. An existing bundle is the content store's
	// answer, so a successful outcome is never recorded per entry.
	PreviewError string
}

func (Entry) TableName() string { return "entries" }

// BeforeSave defaults an unchecked finding. A change is always set by whoever creates or classifies
// the entry; an inventory observation keeps none until the comparison after the read.
func (e *Entry) BeforeSave(*gorm.DB) error {
	if e.MatchedFinding == entity.ScanFinding_SCAN_FINDING_UNSPECIFIED {
		e.MatchedFinding = entity.ScanFinding_SCAN_FINDING_NOT_CHECKED
	}
	return nil
}

// observed is the entry's observed detail, created when the read first records into it.
func (e *Entry) observed() *entity.ScanObservedDetail {
	if e.ObservedDetail == nil {
		e.ObservedDetail = &entity.ScanObservedDetail{}
	}
	return e.ObservedDetail
}

// matched is the entry's matched detail, created when the comparison first records into it.
func (e *Entry) matched() *entity.ScanMatchedDetail {
	if e.MatchedDetail == nil {
		e.MatchedDetail = &entity.ScanMatchedDetail{}
	}
	return e.MatchedDetail
}

// storage is the placement on Media: the order key column with the placement metadata of the detail;
// nil for an entry without either.
func (e *Entry) storage() *entity.StoragePosition {
	if e.ObservedDetail.GetStorage() == nil && len(e.ObservedOrder) == 0 {
		return nil
	}
	return &entity.StoragePosition{Order: e.ObservedOrder, Metadata: e.ObservedDetail.GetStorage()}
}

func (e *Entry) ToEntity() *entity.ScanEntry {
	detail, matched := e.ObservedDetail, e.MatchedDetail
	return &entity.ScanEntry{Id: e.ID, LocationId: e.LocationID, Path: e.Path, Change: e.MatchedChange,
		SizeBytes: e.ObservedSize, Mode: detail.GetMode(), MtimeNs: detail.GetMtimeNs(), Signature: e.ObservedSignature,
		Before: matched.GetPrior(), PositionId: matched.GetPositionId(), Finding: e.MatchedFinding,
		CheckedAtNs: detail.GetCheckedAtNs(), Detail: detail.GetFailure(), PreviewError: e.PreviewError,
		Storage: e.storage(), StoredSizeBytes: e.ObservedStoredSize}
}

type Item = Entry
type Evidence = observation.Evidence

// Position states this Scan entry as the manifest entry a publication consumes.
func (e *Entry) Position() *library.ObservedEntry {
	return &library.ObservedEntry{Path: e.Path, FileID: e.MatchedFileID, Size: e.ObservedSize, Mode: e.ObservedDetail.GetMode(),
		MtimeNS: e.ObservedDetail.GetMtimeNs(), Signature: e.ObservedSignature, TrackingKeys: e.ObservedNative.Keys()}
}

// signatureHash is the SHA-256 a version-1 signature names; nil when the signature is not one.
func signatureHash(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}
