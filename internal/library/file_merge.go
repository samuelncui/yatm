package library

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RemoveFileVersion removes catalog history, leaving independent copies and Preview intact.
// A dry run verifies the same record and reports it without deleting anything.
func (l *Library) RemoveFileVersion(ctx context.Context, fileID, versionID int64, dryRun bool) (int64, error) {
	owned := func(db *gorm.DB) *gorm.DB { return db.Where("id = ? AND file_id = ?", versionID, fileID) }
	if dryRun {
		var version FileVersion
		if err := owned(l.readDB().WithContext(ctx)).First(&version).Error; err != nil {
			return 0, err
		}
		return 1, nil
	}

	// An Archive that saves the same content meanwhile adds a date to the version, or a new version.
	if err := resource.ExclusiveTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		if err := tx.Where("version_id IN (?)", owned(tx.Model(&FileVersion{}).Select("id"))).Delete(&FileVersionArchive{}).Error; err != nil {
			return err
		}
		result := owned(tx).Delete(&FileVersion{})
		if result.Error == nil && result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return result.Error
	}); err != nil {
		return 0, err
	}
	return 1, nil
}

// MergeFileMembers combines an ordered source stream in one metadata transaction; the caller supplies regular group members.
// visit yields unique ascending source IDs in bounded batches and propagates yield errors.
func (l *Library) MergeFileMembers(ctx context.Context, targetID int64,
	visit func(yield func([]int64) error) error, dryRun bool) (int64, error) {
	if visit == nil {
		return 0, fmt.Errorf("merge requires a source visitor")
	}

	// A dry run reports the sources this merge would retire; the caller built them from the authoritative group.
	if dryRun {
		var merged int64
		if err := visit(func(ids []int64) error {
			merged += int64(len(ids))
			return nil
		}); err != nil {
			return 0, err
		}
		return merged, nil
	}

	// Version reassignment, source retirement and annotations must commit together on write failure.
	var merged int64
	err := resource.ExclusiveTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		merged = 0
		var row fileRow
		if err := tx.First(&row, targetID).Error; err != nil {
			return err
		}
		target := row.file()
		trash, err := l.newTrash(ctx, tx)
		if err != nil {
			return err
		}

		// Bounded metadata reads and shared placement preserve source order without per-File hydration.
		if err := visit(func(ids []int64) error {
			for batch := range slices.Chunk(ids, batchSize) {
				stored, err := readFileRows(tx, batch...)
				if err != nil {
					return err
				}
				files := make([]*File, 0, len(batch))
				for _, id := range batch {
					source := stored[id]
					if source == nil {
						return ErrFileNotFound
					}
					files = append(files, source)
				}
				if err := l.mergeSourceMetadata(ctx, tx, files, target); err != nil {
					return err
				}
				if err := mergeSourceVersions(tx, batch, target.ID); err != nil {
					return err
				}
				if err := placeInTrash(ctx, tx, trash.ID, files); err != nil {
					return err
				}
				if err := retireOriginals(tx, batch); err != nil {
					return err
				}
				merged += int64(len(batch))
			}
			return nil
		}); err != nil {
			return err
		}
		return saveFileRow(tx, target)
	})
	if err != nil {
		return 0, err
	}
	return merged, nil
}

// errBothOriginals refuses merging two Files that both have an original: a File holds at most one.
var errBothOriginals = errors.New("both Files have an original")

// mergeOriginal reads the original that merging source into target moves to target: the source's,
// when the target has none. It is nil when the source has none.
func mergeOriginal(tx *gorm.DB, sourceID, targetID int64) (*FileLocation, error) {
	var originals []*FileLocation
	if err := tx.Where("file_id IN ?", []int64{sourceID, targetID}).Find(&originals).Error; err != nil {
		return nil, fmt.Errorf("read merged originals failed, %w", err)
	}
	if len(originals) == 2 {
		return nil, errBothOriginals
	}
	if len(originals) == 1 && originals[0].FileID == sourceID {
		return originals[0], nil
	}
	return nil, nil
}

// moveOriginal gives an original and its tracking keys to a File without an original, replacing the
// keys that File retained, and publishes the change with the Location revision.
func moveOriginal(tx *gorm.DB, original *FileLocation, fileID int64) error {
	// Retained keys named the File's missing original; the moved keys name the new one.
	if err := tx.Where("file_id = ?", fileID).Delete(&FileTrackingKey{}).Error; err != nil {
		return err
	}

	// Only the owner changes; UpdateColumn leaves the other facts and skips the save hooks.
	for _, model := range []any{&FileTrackingKey{}, &FileLocation{}} {
		if err := tx.Model(model).Where("file_id = ?", original.FileID).UpdateColumn("file_id", fileID).Error; err != nil {
			return fmt.Errorf("move original failed, %w", err)
		}
	}

	// A changed original publishes the Location revision, as every other original change does.
	var location Location
	if err := tx.First(&location, original.LocationID).Error; err != nil {
		return err
	}
	return tx.Save(&location).Error
}

// mergeVersions combines the saved versions of one source into target; see mergeSourceVersions.
func mergeVersions(tx *gorm.DB, sourceID, targetID int64) error {
	return mergeSourceVersions(tx, []int64{sourceID}, targetID)
}

// mergeSourceMetadata unions the Notes and Tags of sources, in order, into target: distinct Notes
// append, and the target's Tags become the union, written once.
func (l *Library) mergeSourceMetadata(ctx context.Context, tx *gorm.DB, sources []*File, target *File) error {
	ids := make([]int64, 0, len(sources)+1)
	ids = append(ids, target.ID)
	for _, source := range sources {
		ids = append(ids, source.ID)
	}
	tagsByID, err := l.mGetFileTags(ctx, tx, ids...)
	if err != nil {
		return err
	}

	// Merge distinct notes without silently discarding either File's metadata.
	note, tags := target.Note, slices.Clone(tagsByID[target.ID])
	for _, source := range sources {
		if note == "" {
			note = source.Note
		} else if source.Note != "" && source.Note != note {
			note += "\n\n" + source.Note
		}
		if utf8.RuneCountInString(note) > MaxNoteRunes {
			return usertext.With(fmt.Errorf("merged note exceeds %d characters", MaxNoteRunes), "The merged note is longer than %d characters. Make one of the notes shorter. Then merge again.", MaxNoteRunes)
		}
		tags = append(tags, tagsByID[source.ID]...)
	}
	merged, err := normalizeTags(tags)
	if err != nil {
		return err
	}
	if !slices.Equal(merged, tagsByID[target.ID]) {
		if err := replaceFileTags(ctx, tx, []int64{target.ID}, merged); err != nil {
			return err
		}
	}
	target.Note = note
	return nil
}

// mergeSourceVersions combines the saved versions of sources, given in ascending File ID order,
// into target by signature. Source order, then version order, chooses deterministically: a
// signature the target already holds merges the source's save observations into the target's
// version and removes the source's, and any other version moves to the target, where later equal
// versions merge into it. Each page of source versions costs a fixed number of statements.
func mergeSourceVersions(tx *gorm.DB, sourceIDs []int64, targetID int64) error {
	var afterFile, afterID int64
	for {
		var versions []FileVersion
		if err := tx.Select("id", "file_id", "signature").
			Where("file_id IN ? AND (file_id, id) > (?, ?)", sourceIDs, afterFile, afterID).
			Order("file_id, id").Limit(batchSize).Find(&versions).Error; err != nil {
			return err
		}
		if len(versions) == 0 {
			return nil
		}
		last := versions[len(versions)-1]
		afterFile, afterID = last.FileID, last.ID

		// The target's versions with these signatures include ones that earlier pages moved there.
		signatures := make([][]byte, 0, len(versions))
		for _, version := range versions {
			signatures = append(signatures, version.Signature)
		}
		var held []FileVersion
		if err := tx.Select("id", "signature").Where("file_id = ? AND signature IN ?", targetID, signatures).
			Find(&held).Error; err != nil {
			return err
		}
		preferred := make(map[string]int64, len(held)+len(versions))
		for _, version := range held {
			preferred[string(version.Signature)] = version.ID
		}
		merged := make(map[int64]int64)
		var moved []int64
		for _, version := range versions {
			if id, found := preferred[string(version.Signature)]; found {
				merged[version.ID] = id
				continue
			}
			preferred[string(version.Signature)] = version.ID
			moved = append(moved, version.ID)
		}
		if err := mergeVersionArchives(tx, merged); err != nil {
			return err
		}
		if len(moved) == 0 {
			continue
		}
		if err := tx.Model(&FileVersion{}).Where("id IN ?", moved).UpdateColumn("file_id", targetID).Error; err != nil {
			return err
		}
	}
}

// mergeVersionArchives copies the real save observations of merged source versions to the versions
// they merge into, in bounded pages and never recording the merge time as a save, then removes the
// source versions. The preferred version keeps its content metadata unchanged.
func mergeVersionArchives(tx *gorm.DB, merged map[int64]int64) error {
	if len(merged) == 0 {
		return nil
	}
	sources := slices.Sorted(maps.Keys(merged))
	var afterVersion, afterTime int64
	for {
		var observations []FileVersionArchive
		if err := tx.Where("version_id IN ? AND (version_id, archived_at_ns) > (?, ?)", sources, afterVersion, afterTime).
			Order("version_id, archived_at_ns").Limit(batchSize).Find(&observations).Error; err != nil {
			return err
		}
		if len(observations) == 0 {
			break
		}
		last := observations[len(observations)-1]
		afterVersion, afterTime = last.VersionID, last.ArchivedAtNS
		for index := range observations {
			observations[index].VersionID = merged[observations[index].VersionID]
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&observations).Error; err != nil {
			return err
		}
	}
	return removeVersions(tx, tx.Model(&FileVersion{}).Where("id IN ?", sources))
}

// removeVersions deletes saved observations and their selected versions in the caller's transaction.
// Positions and Preview are independent; removing history never reconciles archive coverage.
func removeVersions(tx, versions *gorm.DB) error {
	if err := tx.Where("version_id IN (?)", versions.Select("id")).Delete(&FileVersionArchive{}).Error; err != nil {
		return err
	}
	return versions.Delete(&FileVersion{}).Error
}
