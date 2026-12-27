package restore

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// applySpec freezes explicit archived versions; current originals never choose restore content.
func (a *jobRestoreRunner) applySpec(ctx context.Context, spec *entity.RestoreJobSpec) error {
	// Exclude Library replacement for the complete manifest-building attempt.
	if len(spec.FileVersionIds) == 0 && len(spec.Selections) == 0 {
		return fmt.Errorf("Restore requires FileVersions or file selections")
	}
	if _, err := a.exe.RestoreOutputPath(ctx, spec.Destination, ""); err != nil {
		return err
	}

	// Select all versions before deciding which one may reconnect the source File.
	var config Config
	if err := a.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return err
	}
	if !config.ManifestFrozen {
		a.progress.Drop()
		progress := a.progress.Get()
		if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return a.buildManifest(ctx, spec, tx, progress) }); err != nil {
			return err
		}
	}
	// Output preparation may checkpoint items, which advance the summary from this count.
	if err := a.recountSummary(ctx); err != nil {
		return err
	}
	if err := a.prepareOutputs(ctx); err != nil {
		return err
	}
	a.progress.Drop()
	return nil
}

func (a *jobRestoreRunner) buildManifest(ctx context.Context, spec *entity.RestoreJobSpec, db *gorm.DB, progress *executor.Progress) error {
	// Rebuild only incomplete manifests; Create validated the version policy.
	if err := a.resetManifest(ctx, db); err != nil {
		return err
	}
	var totalFiles, totalBytes int64
	frozen, page := make(map[int64]bool), make([]*File, 0, batchSize)
	addPage := func() error {
		if len(page) == 0 {
			return nil
		}
		if err := db.CreateInBatches(page, batchSize).Error; err != nil {
			return err
		}

		// Copies known to be damaged are candidates beside a usable one only when the Job allows them; a
		// version without a usable copy waits for the planning below.
		usable, err := a.addCopies(ctx, db, frozen, page, false)
		if err != nil {
			return err
		}
		if spec.AllowDamagedCopies {
			readable := slices.DeleteFunc(slices.Clone(page), func(file *File) bool { return !usable[file.ItemID] })
			if _, err := a.addCopies(ctx, db, frozen, readable, true); err != nil {
				return err
			}
		}
		for _, file := range page {
			totalFiles, totalBytes = totalFiles+1, totalBytes+file.Size
		}
		progress.SetGlobalTotal(totalBytes, totalFiles)
		page = page[:0]
		return nil
	}
	appendVersion := func(item *library.RestoreSelectionItem) error {
		// A File never saved has nothing to restore and is left out with a notice. Missing policy
		// matches require explicit omission; unavailable physical copies never do.
		version := item.Version
		if version == nil {
			if item.Resolution.Match == entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_NO_SAVED_VERSION {
				a.logger.Warnf("Leaving out File %d (%s): it has no saved version", item.File.ID, item.Path)
				return nil
			}
			if spec.SkipUnmatchedVersions {
				a.logger.Infof("Skipping File %d: no version matches the restore cutoff (%s)", item.File.ID, item.Resolution.Match)
				return nil
			}
			return usertext.With(fmt.Errorf("File %d has no matching restore version (%s)", item.File.ID, item.Resolution.Match), "No saved version of %q matches the selected time. Change the time, or skip files without a match.", item.Path)
		}
		id := version.ID
		if !version.HasRestoreIntegrity() {
			return usertext.With(fmt.Errorf("FileVersion %d has no supported restore integrity facts", id), "YATM cannot verify the saved version of %q, so it cannot restore it. Remove this file from the selection.", item.Path)
		}

		// Freeze the logical output name; preparation assigns its output path from it.
		target := item.Path
		if err := entity.ValidateRelativePath(target); err != nil {
			return err
		}
		file := item.File
		selected := &entity.RestoreSelected{FileVersionId: id, ParentId: file.ParentID, Name: file.Name, DesiredPath: target,
			Signature: version.Signature, Mode: version.Mode, MtimeNs: version.MtimeNS, Reconnect: true}
		page = append(page, &File{ItemID: id, FileID: version.FileID, Size: version.Size, LastArchivedAtNS: version.LastArchivedAtNS,
			Selected: selected, OutputStage: entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_PENDING})
		if len(page) < batchSize {
			return nil
		}
		return addPage()
	}

	// Resolve choices through the same paged policy walker used by the waitlist estimate.
	if err := a.exe.Lib().WalkRestoreSelections(ctx, spec.Selections, spec.FileVersionIds, spec.VersionPolicy, appendVersion); err != nil {
		return err
	}
	if err := addPage(); err != nil {
		return err
	}
	if totalFiles == 0 {
		return usertext.With(fmt.Errorf("Restore selection contains no matching saved versions"), "The selection contains no saved version to restore. Select files that have saved versions.")
	}
	if err := freezeFileSelections(db); err != nil {
		return err
	}

	// A version that neither a copy nor its Media series gives cannot become an executable restore item.
	lost, err := a.planRebuilds(ctx, db)
	if err != nil {
		return err
	}
	if len(lost) > 0 {
		return usertext.With(fmt.Errorf("FileVersion %d has no archived copy that can be restored, %w", lost[0].fileVersionID, lost[0].reason), "YATM found no usable copy of %d selected files. If a damaged copy exists, select Allow damaged copies. If not, remove these files from the selection.", len(lost))
	}
	return db.Model(&Config{}).Where("id = ?", 1).Update("manifest_frozen", true).Error
}

// addCopies adds the copies of the versions of files that Restore reads, or with damaged the copies known to be
// damaged that it may read when the Job allows them, and returns the items it found any for.
// frozen holds the Media whose facts the manifest already has.
func (a *jobRestoreRunner) addCopies(ctx context.Context, db *gorm.DB, frozen map[int64]bool, files []*File, damaged bool) (map[int64]bool, error) {
	signatures, items := make([][]byte, 0, len(files)), make(map[string][]int64, len(files))
	for _, file := range files {
		signature := file.Selected.GetSignature()
		if len(items[string(signature)]) == 0 {
			signatures = append(signatures, signature)
		}
		items[string(signature)] = append(items[string(signature)], file.ItemID)
	}

	// A usable copy is healthy; the others that the Job may allow come in a pass of their own.
	health := library.RestoreCandidateHealth(damaged)
	if damaged {
		health = slices.DeleteFunc(health, library.PositionRestoreEligible)
	}
	positions, err := a.exe.Lib().ReadCopyOnEachMedia(ctx, signatures, health)
	if err != nil {
		return nil, err
	}

	// Physical candidates are independent of who owns the version.
	found, copies := make(map[int64]bool, len(files)), make([]*Copy, 0, len(positions))
	for _, position := range positions {
		if !frozen[position.MediaID] {
			media, err := a.exe.Lib().GetMedia(ctx, position.MediaID)
			if err != nil {
				return nil, err
			}
			if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(freezeMedia(media)).Error; err != nil {
				return nil, err
			}
			frozen[position.MediaID] = true
		}
		for _, itemID := range items[string(position.Signature)] {
			found[itemID] = true
			copies = append(copies, newCopy(itemID, position, damaged))
		}
	}
	return found, db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "item_id"}, {Name: "media_id"}, {Name: "rebuild"}}, DoNothing: true,
	}).CreateInBatches(copies, batchSize).Error
}

// newCopy is a copy on Media as a candidate for an item.
func newCopy(itemID int64, position *library.Position, damaged bool) *Copy {
	var metadata *entity.StorageMetadata
	if position.StorageMetadata != nil {
		metadata = proto.Clone(position.StorageMetadata).(*entity.StorageMetadata)
	}
	copy := &Copy{
		ItemID: itemID, Status: entity.CopyStatus_COPY_STATUS_PENDING, MediaID: position.MediaID, Failed: damaged,
		PlacementOrder: position.StorageOrder(), PlacementPath: position.Path,
		PlacementDetail: &entity.RestoreCopyPlacement{PositionId: position.ID, StorageMetadata: metadata,
			StoredSize: position.StoredSize}}
	if damaged {
		copy.HealthDetail = &entity.RestoreCopyHealth{Status: position.HealthStatus, CheckedAtNs: position.HealthDetail.GetCheckedAtNs()}
	}
	return copy
}

func (a *jobRestoreRunner) resetManifest(ctx context.Context, db *gorm.DB) error {
	// Build the initial manifest from the complete creation specification.
	if err := db.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&Copy{}).Error; err != nil {
		return err
	}
	if err := db.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&Media{}).Error; err != nil {
		return err
	}
	return db.WithContext(ctx).Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&File{}).Error
}
