package library

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// FileVersionArchive retains an evidenced successful save time, not a content or directory snapshot.
type FileVersionArchive struct {
	VersionID    int64 `gorm:"primaryKey;autoIncrement:false" json:"version_id"`
	ArchivedAtNS int64 `gorm:"primaryKey;autoIncrement:false" json:"archived_at_ns,string"`
}

func (v *FileVersionArchive) BeforeSave(*gorm.DB) error {
	if v.VersionID <= 0 || v.ArchivedAtNS == 0 {
		return fmt.Errorf("archive observation requires a version and nonzero save time")
	}
	return nil
}

func recordVersionArchives(tx *gorm.DB, versionID int64, dates ...*int64) error {
	// Repeated publication of an evidenced endpoint cannot create another observation; equal endpoints insert once.
	for _, date := range dates {
		if date == nil {
			continue
		}
		observation := &FileVersionArchive{VersionID: versionID, ArchivedAtNS: *date}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(observation).Error; err != nil {
			return fmt.Errorf("record archive observation failed, version_id=%d, %w", versionID, err)
		}
	}
	return nil
}

// ResolveRestoreVersions resolves the saved content of each of a bounded page of Files, by File ID.
func (l *Library) ResolveRestoreVersions(
	ctx context.Context, fileIDs []int64, policy *entity.RestoreVersionPolicy,
) (map[int64]*entity.RestoreVersionResolution, error) {
	latest, err := latestVersions(l.readDB().WithContext(ctx), fileIDs)
	if err != nil {
		return nil, err
	}
	resolutions := make(map[int64]*entity.RestoreVersionResolution, len(fileIDs))
	for _, fileID := range fileIDs {
		version := latest[fileID]
		switch {
		case version == nil:
			resolutions[fileID] = &entity.RestoreVersionResolution{FileId: fileID, Match: entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_NO_SAVED_VERSION}
		case policy == nil || policy.BeforeAtNs == nil:
			// Ordinary latest selection includes versions with unknown dates.
			resolutions[fileID] = &entity.RestoreVersionResolution{FileId: fileID, Version: version.ToEntity(), ArchivedAtNs: version.LastArchivedAtNS,
				Match: entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_MATCHED}
		default:
			if resolutions[fileID], err = l.resolveRestoreCutoff(ctx, fileID, *policy.BeforeAtNs); err != nil {
				return nil, err
			}
		}
	}
	return resolutions, nil
}

// resolveRestoreCutoff resolves the content a File with saved versions had last been saved with at a cutoff,
// without replacing a missing match with newer content.
func (l *Library) resolveRestoreCutoff(ctx context.Context, fileID, cutoff int64) (*entity.RestoreVersionResolution, error) {
	// Read only the newest eligible observation; the version relation scopes the indexed history.
	db := l.readDB().WithContext(ctx)
	var observed FileVersionArchive
	if err := db.Model(&FileVersionArchive{}).Select("file_version_archives.*").
		Joins("JOIN file_versions ON file_versions.id = file_version_archives.version_id").
		Where("file_versions.file_id = ? AND file_version_archives.archived_at_ns <= ?", fileID, cutoff).
		Order("file_version_archives.archived_at_ns DESC, file_version_archives.version_id DESC").Limit(1).Find(&observed).Error; err != nil {
		return nil, fmt.Errorf("resolve archive history failed, file_id=%d, %w", fileID, err)
	}

	if observed.VersionID != 0 {
		version, err := l.GetFileVersion(ctx, observed.VersionID)
		if err != nil {
			return nil, err
		}
		return &entity.RestoreVersionResolution{FileId: fileID, Version: version.ToEntity(), ArchivedAtNs: &observed.ArchivedAtNS,
			Match: entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_MATCHED}, nil
	}

	// Unknown dates cannot prove that every backup is later than the requested cutoff.
	var undated FileVersion
	if err := db.Model(&FileVersion{}).Where("file_id = ? AND NOT EXISTS (SELECT 1 FROM file_version_archives WHERE version_id = file_versions.id)", fileID).
		Select("id").Limit(1).Find(&undated).Error; err != nil {
		return nil, fmt.Errorf("resolve undated versions failed, file_id=%d, %w", fileID, err)
	}
	match := entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_AFTER_CUTOFF
	if undated.ID != 0 {
		match = entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_DATE_UNKNOWN
	}
	return &entity.RestoreVersionResolution{FileId: fileID, Match: match}, nil
}

func (l *Library) exportVersionArchives(ctx context.Context, encoder *json.Encoder) error {
	// Continue on both primary-key fields so one repeatedly saved version may span many pages.
	var versionID, archivedAt int64
	for {
		var rows []*FileVersionArchive
		if err := l.db.WithContext(ctx).
			Where("(version_id, archived_at_ns) > (?, ?)", versionID, archivedAt).
			Order("version_id, archived_at_ns").Limit(batchSize).Find(&rows).Error; err != nil {
			return fmt.Errorf("export archive observations failed, %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := encoder.Encode(jsonlOutputRecord{Type: recordTypeFileVersionArchive, Data: row}); err != nil {
				return err
			}
		}
		last := rows[len(rows)-1]
		versionID, archivedAt = last.VersionID, last.ArchivedAtNS
	}
}
