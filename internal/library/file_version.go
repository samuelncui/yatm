package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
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

func (v *FileVersion) BeforeSave(*gorm.DB) error {
	if v.FileID <= 0 || len(v.Signature) == 0 {
		return fmt.Errorf("FileVersion requires a File and nonempty content signature")
	}
	return nil
}

// AfterCreate records the save times a new version was created with as its archive observations.
func (v *FileVersion) AfterCreate(tx *gorm.DB) error {
	return recordVersionArchives(tx, v.ID, v.FirstArchivedAtNS, v.LastArchivedAtNS)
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
func recordVersion(tx *gorm.DB, value *FileVersion) (*FileVersion, error) {
	// Content equality never supplies a different File's ownership or restore metadata.
	var owner fileRow
	if err := tx.Select("id", "kind").First(&owner, value.FileID).Error; err != nil {
		return nil, fmt.Errorf("resolve archived File failed, %w", err)
	}
	if owner.Kind != entity.FileKind_FILE_KIND_REGULAR {
		return nil, fmt.Errorf("directories cannot own FileVersions")
	}
	return recordRegularVersion(tx, value)
}

// recordRegularVersion records content for a File the caller has already resolved as regular.
func recordRegularVersion(tx *gorm.DB, value *FileVersion) (*FileVersion, error) {
	if err := value.BeforeSave(tx); err != nil {
		return nil, err
	}
	var stored FileVersion
	if err := tx.Where("file_id = ? AND signature = ?", value.FileID, value.Signature).Limit(1).Find(&stored).Error; err != nil {
		return nil, fmt.Errorf("find archived content failed, %w", err)
	}
	if stored.ID == 0 {
		if err := tx.Create(value).Error; err != nil {
			return nil, fmt.Errorf("create FileVersion failed, %w", err)
		}
		return value, nil
	}

	// A repeated copy adds only a save time, not saved content; retain each evidenced save, including
	// intermediate returns to this content state.
	if err := recordVersionArchives(tx, stored.ID, value.FirstArchivedAtNS, value.LastArchivedAtNS); err != nil {
		return nil, err
	}
	if err := tx.Select(versionDatesSelect).First(&stored, stored.ID).Error; err != nil {
		return nil, fmt.Errorf("read archived content failed, %w", err)
	}
	return &stored, nil
}

// CountFileVersions counts the saved versions of the given Files.
func (l *Library) CountFileVersions(ctx context.Context, fileIDs []int64) (int64, error) {
	var total int64
	for batch := range slices.Chunk(uniqueFileIDs(fileIDs), batchSize) {
		var count int64
		if err := l.readDB().WithContext(ctx).Model(&FileVersion{}).Where("file_id IN ?", batch).Count(&count).Error; err != nil {
			return 0, fmt.Errorf("count saved versions failed, %w", err)
		}
		total += count
	}
	return total, nil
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
	var version FileVersion
	if err := l.readDB().WithContext(ctx).Select(versionDatesSelect).Where("file_id = ?", fileID).Order(versionLastArchivedSQL("file_versions") + " DESC, id DESC").First(&version).Error; err != nil {
		return nil, fmt.Errorf("File %d has no saved version: %w", fileID, err)
	}
	return &version, nil
}

func (l *Library) ListFileVersions(ctx context.Context, fileID, after int64, limit int) ([]*FileVersion, bool, error) {
	// An ID cursor avoids reordering history when unchanged content is archived again.
	if fileID <= 0 || after < 0 || limit <= 0 || limit > 1000 {
		return nil, false, fmt.Errorf("invalid FileVersion page")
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
