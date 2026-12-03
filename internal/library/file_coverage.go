package library

import (
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// reconcileCoveredVersions retains saved original contents within their publication transaction.
// The caller scopes originals to the changed Location or inventory, or the complete imported catalog.
func reconcileCoveredVersions(tx, originals *gorm.DB) error {
	// Match only observed content with physical coverage, never another File's entire history.
	copies := tx.Model(ModelPosition).Select("1").
		Where("positions.signature = file_locations.signature AND positions.is_dir = ?", false)
	versions := tx.Model(&FileVersion{}).Select("1").
		Where("file_versions.file_id = file_locations.file_id AND file_versions.signature = file_locations.signature")
	query := originals.Model(&FileLocation{}).Select("file_locations.*").
		Joins("JOIN files ON files.id = file_locations.file_id").
		Where("files.kind = ? AND file_locations.signature IS NOT NULL", entity.FileKind_FILE_KIND_REGULAR).
		Where("EXISTS (?) AND NOT EXISTS (?)", copies, versions)

	// Page by immutable File identity; new versions remove candidates without offset skipping.
	var after int64
	for {
		var values []*FileLocation
		if err := query.Session(&gorm.Session{}).Where("file_locations.file_id > ?", after).
			Order("file_locations.file_id").Limit(batchSize).Find(&values).Error; err != nil {
			return fmt.Errorf("find covered originals after File %d failed, %w", after, err)
		}
		if len(values) == 0 {
			return nil
		}
		for _, original := range values {
			version, err := versionFromCoverage(tx, original)
			if err != nil {
				return err
			}
			if _, err := recordRegularVersion(tx, version); err != nil {
				return fmt.Errorf("retain covered original failed, file_id=%d, %w", original.FileID, err)
			}
			after = original.FileID
		}
	}
}

func versionFromCoverage(tx *gorm.DB, original *FileLocation) (*FileVersion, error) {
	// A matching signature must not hide contradictory content facts on any candidate copy.
	version := &FileVersion{FileID: original.FileID, Signature: original.Signature,
		Size: original.Size, Mode: original.Mode, MtimeNS: original.MtimeNS}

	// Existing archive dates are evidence; copy mtimes and the association time are not.
	var dates struct {
		FirstArchivedAtNS *int64
		LastArchivedAtNS  *int64
	}
	if err := tx.Model(&FileVersionArchive{}).
		Select("MIN(file_version_archives.archived_at_ns) AS first_archived_at_ns, MAX(file_version_archives.archived_at_ns) AS last_archived_at_ns").
		Joins("JOIN file_versions ON file_versions.id = file_version_archives.version_id").
		Where("file_versions.signature = ? AND file_versions.size = ?", version.Signature, version.Size).Scan(&dates).Error; err != nil {
		return nil, fmt.Errorf("read evidenced archive dates failed, file_id=%d, %w", original.FileID, err)
	}
	version.FirstArchivedAtNS, version.LastArchivedAtNS = dates.FirstArchivedAtNS, dates.LastArchivedAtNS
	return version, nil
}
