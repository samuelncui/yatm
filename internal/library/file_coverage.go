package library

import (
	"fmt"
	"slices"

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
	covered := originals.Model(&FileLocation{}).
		Select("file_locations.file_id, file_locations.signature, file_locations.size, file_locations.mode, file_locations.mtime_ns").
		Joins("JOIN files ON files.id = file_locations.file_id").
		Where("files.kind = ? AND file_locations.signature IS NOT NULL", entity.FileKind_FILE_KIND_REGULAR).
		Where("EXISTS (?) AND NOT EXISTS (?)", copies, versions).
		Order("file_locations.file_id")

	// The database selects and records them in one statement, since there may be one for every File. Another
	// transaction may be recording the same content; the version is then its own.
	var ids []int64
	if err := tx.Raw("INSERT INTO file_versions (file_id, signature, size, mode, mtime_ns) ? ON CONFLICT DO NOTHING RETURNING id", covered).
		Scan(&ids).Error; err != nil {
		return fmt.Errorf("retain covered originals failed, %w", err)
	}

	// Existing archive dates of the same content are evidence; copy mtimes and the association time are not. A
	// matching signature must not hide contradictory content facts, so the size must match too.
	for batch := range slices.Chunk(ids, batchSize) {
		contents := tx.Model(&FileVersion{}).Select("signature").Where("id IN ?", batch)
		for _, endpoint := range []string{"MIN", "MAX"} {
			dates := tx.Table("file_versions AS saved").
				Select("saved.signature, saved.size, "+endpoint+"(archive.archived_at_ns) AS archived_at_ns").
				Joins("JOIN file_version_archives AS archive ON archive.version_id = saved.id").
				Where("saved.signature IN (?)", contents).Group("saved.signature, saved.size")
			if err := tx.Exec("INSERT INTO file_version_archives (version_id, archived_at_ns) "+
				"SELECT version.id, dates.archived_at_ns FROM file_versions AS version "+
				"JOIN (?) AS dates ON dates.signature = version.signature AND dates.size = version.size "+
				"WHERE version.id IN ? ON CONFLICT DO NOTHING", dates, batch).Error; err != nil {
				return fmt.Errorf("record evidenced archive dates failed, %w", err)
			}
		}
	}
	return nil
}
