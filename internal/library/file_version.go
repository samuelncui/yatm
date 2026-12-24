package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FileVersion retains one File's archived content, independently of physical copies.
type FileVersion struct {
	ID        int64  `gorm:"primaryKey;autoIncrement" json:"id"`
	FileID    int64  `gorm:"not null;uniqueIndex:idx_file_versions_content,priority:1" json:"file_id"`
	Signature []byte `gorm:"type:varbinary(256);not null;uniqueIndex:idx_file_versions_content,priority:2;index:idx_file_versions_signature" json:"signature"`
	Size      int64  `json:"size"`
	Mode      uint32 `json:"mode"`
	MtimeNS   int64  `json:"mtime_ns,string"`

	// FirstArchivedAtNS and LastArchivedAtNS are computed from file_version_archives, the only record
	// of when a version was saved: queries that need them select versionDatesSelect. Recording a
	// version also reads them as the save times to record.
	FirstArchivedAtNS *int64 `gorm:"->;-:migration" json:"-"`
	LastArchivedAtNS  *int64 `gorm:"->;-:migration" json:"-"`
}

// versionDatesSelect selects a version with its earliest and latest save times.
const versionDatesSelect = "file_versions.*, " +
	"(SELECT MIN(archived_at_ns) FROM file_version_archives WHERE version_id = file_versions.id) AS first_archived_at_ns, " +
	"(SELECT MAX(archived_at_ns) FROM file_version_archives WHERE version_id = file_versions.id) AS last_archived_at_ns"

// versionLastArchivedSQL is the latest save time of the version in the given table alias, which orders
// a File's versions from the most recently saved.
func versionLastArchivedSQL(alias string) string {
	return fmt.Sprintf("(SELECT MAX(archived_at_ns) FROM file_version_archives WHERE version_id = %s.id)", alias)
}

// latestVersions reads the most recently saved version of each of the Files, by File ID, and leaves out a File
// without one; the caller bounds the IDs to one batch.
func latestVersions(tx *gorm.DB, fileIDs []int64) (map[int64]*FileVersion, error) {
	versions, err := versionsLatestFirst(tx, fileIDs)
	if err != nil {
		return nil, err
	}
	latest := make(map[int64]*FileVersion, len(fileIDs))
	for _, version := range versions {
		if latest[version.FileID] == nil {
			latest[version.FileID] = version
		}
	}
	return latest, nil
}

// latestFirst orders the versions of a File from the most recently saved one; lastArchived is the SQL of their last
// save time. A version that no save time is known of comes last, and of equal ones the newer row first.
func latestFirst(lastArchived string) string { return lastArchived + " DESC NULLS LAST, id DESC" }

// versionsLatestFirst reads the versions of the Files, those of one File together and the latest first.
func versionsLatestFirst(tx *gorm.DB, fileIDs []int64) ([]*FileVersion, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	var versions []*FileVersion
	if err := tx.Select(versionDatesSelect).Where("file_id IN ?", fileIDs).
		Order("file_id, " + latestFirst("last_archived_at_ns")).Find(&versions).Error; err != nil {
		return nil, fmt.Errorf("read saved versions of Files failed, %w", err)
	}
	return versions, nil
}

func (v *FileVersion) BeforeSave(*gorm.DB) error {
	if v.FileID <= 0 || len(v.Signature) == 0 {
		return fmt.Errorf("FileVersion requires a File and nonempty content signature")
	}
	return nil
}

// AfterCreate records the save times a new version was created with as its archive observations.
func (v *FileVersion) AfterCreate(tx *gorm.DB) error {
	saves := v.saves(v.ID)
	if len(saves) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&saves).Error
}

// saves are the archive observations that the save times of v state for the stored version id.
func (v *FileVersion) saves(id int64) []FileVersionArchive {
	var saves []FileVersionArchive
	for _, date := range []*int64{v.FirstArchivedAtNS, v.LastArchivedAtNS} {
		if date != nil {
			saves = append(saves, FileVersionArchive{VersionID: id, ArchivedAtNS: *date})
		}
	}
	return saves
}

func (v *FileVersion) ToEntity() *entity.FileVersion {
	return &entity.FileVersion{Id: v.ID, FileId: v.FileID, Signature: v.Signature, Sha256: contentHash(v.Signature),
		SizeBytes: v.Size, Mode: v.Mode, MtimeNs: v.MtimeNS,
		FirstArchivedAtNs: v.FirstArchivedAtNS, LastArchivedAtNs: v.LastArchivedAtNS}
}

// HasRestoreIntegrity is a Restore consumer requirement, not a signature admission rule: the content
// must be named by a version-1 signature.
func (v *FileVersion) HasRestoreIntegrity() bool {
	return entity.ValidateFileSignature(v.Signature) == nil
}

// recordVersion belongs to the transaction publishing archive inventory or a covered original.
func recordVersion(tx *gorm.DB, value *FileVersion) error {
	// Content equality never supplies a different File's ownership or restore metadata.
	var owner fileRow
	if err := tx.Select("id", "kind").First(&owner, value.FileID).Error; err != nil {
		return fmt.Errorf("resolve archived File failed, %w", err)
	}
	if owner.Kind != entity.FileKind_FILE_KIND_REGULAR {
		return fmt.Errorf("directories cannot own FileVersions")
	}
	return recordRegularVersions(tx, value)
}

// fileVersionKey is a File and one content it holds.
type fileVersionKey struct {
	fileID    int64
	signature string
}

// recordRegularVersions records content for Files the caller has already resolved as regular. Content that a File
// already has keeps its version, which only gets the save times.
func recordRegularVersions(tx *gorm.DB, values ...*FileVersion) error {
	for chunk := range slices.Chunk(values, positionBatchSize) {
		// The rows are copies, because the statement gives IDs in the order of the rows it wrote, not of all.
		rows, saved := make([]FileVersion, 0, len(chunk)), make([]int64, 0, len(chunk))
		for _, value := range chunk {
			if err := value.BeforeSave(tx); err != nil {
				return err
			}
			if rows = append(rows, *value); value.FirstArchivedAtNS != nil || value.LastArchivedAtNS != nil {
				saved = append(saved, value.FileID)
			}
		}
		if err := tx.Session(&gorm.Session{SkipHooks: true}).Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error; err != nil {
			return fmt.Errorf("create FileVersions failed, %w", err)
		}
		if len(saved) == 0 {
			continue
		}

		// Retain each evidenced save, also of content that was there, including intermediate returns to it. The
		// Files alone name the versions: SQLite would look every pair of a File and a content up.
		var stored []FileVersion
		if err := tx.Select("id", "file_id", "signature").Where("file_id IN ?", saved).Find(&stored).Error; err != nil {
			return fmt.Errorf("find archived content failed, %w", err)
		}
		ids := make(map[fileVersionKey]int64, len(stored))
		for _, version := range stored {
			ids[fileVersionKey{version.FileID, string(version.Signature)}] = version.ID
		}
		var saves []FileVersionArchive
		for _, value := range chunk {
			saves = append(saves, value.saves(ids[fileVersionKey{value.FileID, string(value.Signature)}])...)
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&saves).Error; err != nil {
			return fmt.Errorf("record archive observations failed, %w", err)
		}
	}
	return nil
}

func (l *Library) GetFileVersion(ctx context.Context, id int64) (*FileVersion, error) {
	if id <= 0 {
		return nil, fmt.Errorf("invalid FileVersion ID %d", id)
	}
	var value FileVersion
	if err := l.readDB().WithContext(ctx).Select(versionDatesSelect).First(&value, id).Error; err != nil {
		return nil, fmt.Errorf("get FileVersion failed, %w", err)
	}
	return &value, nil
}

// LatestFileVersion selects saved content by its most recent successful archive, not row creation order.
func (l *Library) LatestFileVersion(ctx context.Context, fileID int64) (*FileVersion, error) {
	versions, err := latestVersions(l.readDB().WithContext(ctx), []int64{fileID})
	if err != nil {
		return nil, err
	}
	version := versions[fileID]
	if version == nil {
		return nil, fmt.Errorf("File %d has no saved version: %w", fileID, gorm.ErrRecordNotFound)
	}
	return version, nil
}

func (l *Library) ListFileVersions(ctx context.Context, fileID, after int64, limit int) ([]*FileVersion, bool, error) {
	// An ID cursor avoids reordering history when unchanged content is archived again.
	if fileID <= 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, false, fmt.Errorf("%w of FileVersions", ErrInvalidPage)
	}
	var values []*FileVersion
	if err := l.readDB().WithContext(ctx).Select(versionDatesSelect).Where("file_id = ? AND file_versions.id > ?", fileID, after).
		Order("file_versions.id").Limit(limit + 1).Find(&values).Error; err != nil {
		return nil, false, fmt.Errorf("list FileVersions failed, %w", err)
	}

	// Keep the sentinel out of the returned page.
	more := len(values) > limit
	if more {
		values = values[:limit]
	}
	return values, more, nil
}
