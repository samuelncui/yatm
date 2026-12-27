package restore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// resultOverlap bounds the intermediate results, besides the largest one, that wait to be deleted until
// the ones that replace them are recorded: what a Media delivers in the few seconds that takes.
const resultOverlap = 1 << 30

// errRebuildDiffers ends the rebuild of a file: its sources are what the Library records and gave other
// content.
var errRebuildDiffers = errors.New("the rebuilt copy differs from the selected version")

// lostFile is a file that neither a copy nor a rebuild restores.
type lostFile struct {
	itemID        int64
	fileVersionID int64
	reason        error
}

// planRebuilds decides where every unfinished file without a usable copy comes from: the raw copy in the
// scratch directories or a rebuild from its Media series, and copies known to be damaged only when neither
// is possible and the Job allows them. It adds the Media they need to the manifest and returns the files
// that are left without anything to try. A planned rebuild stays as it is while its sources last.
//
// Preparation calls it on its manifest and every Media operation when it ends.
func (a *jobRestoreRunner) planRebuilds(ctx context.Context, db *gorm.DB) ([]lostFile, error) {
	planner := a.newRebuildPlanner()
	if err := planner.failLostCopies(ctx, db); err != nil {
		return nil, err
	}
	if err := planner.suspectCopies(ctx, db); err != nil {
		return nil, err
	}
	loaded, err := loadedMedia(ctx, db)
	if err != nil {
		return nil, err
	}

	// Keep what is planned, and look for a solution of everything else before choosing Media. Many files lie
	// in the same data shards, and what makes them is kept once for all of them.
	var planned []*plannedRebuild
	var lost []lostFile
	distinct := make(map[string]*pieceSystem)
	for after, more := int64(0), true; more; {
		files, err := unplannedFiles(ctx, db, after)
		if err != nil {
			return nil, err
		}
		more = len(files) == batchSize
		var renewed []savedRebuild
		for i := range files {
			file := &files[i]
			after = file.ItemID
			kept, found, reason, err := planner.plan(ctx, file)
			if err != nil {
				return nil, err
			}
			switch {
			case kept != nil:
				for _, mediaID := range neededMedia(kept) {
					loaded[mediaID] = true
				}
				if !proto.Equal(kept, file.Rebuild) {
					renewed = append(renewed, savedRebuild{itemID: file.ItemID, rebuild: kept})
				}
			case found != nil:
				found.itemID = file.ItemID
				for j, system := range found.systems {
					signature := system.signature()
					if distinct[signature] == nil {
						distinct[signature] = system
					}
					found.systems[j] = distinct[signature]
				}
				planned = append(planned, found)
			default:
				left, err := a.withoutRebuild(ctx, db, planner, file)
				if err != nil {
					return nil, err
				}
				if !left {
					lost = append(lost, lostFile{itemID: file.ItemID, fileVersionID: file.Selected.GetFileVersionId(), reason: reason})
				}
			}
		}
		if err := planner.save(ctx, db, renewed); err != nil {
			return nil, err
		}
	}

	// Choose the Media for all files together.
	rank := rankMedia(chooseMedia(slices.Collect(maps.Values(distinct)), loaded), loaded)
	for page := range slices.Chunk(planned, batchSize) {
		saved := make([]savedRebuild, len(page))
		for i, rebuild := range page {
			if err := rebuild.complete(rank); err != nil {
				return nil, err
			}
			saved[i] = savedRebuild{itemID: rebuild.itemID, rebuild: rebuild.rebuild}
		}
		if err := planner.save(ctx, db, saved); err != nil {
			return nil, err
		}
	}
	return lost, planner.dropLostCopies(ctx, db)
}

// usableCopy selects the pending copies that Restore reads before anything else.
func usableCopy(db *gorm.DB) *gorm.DB {
	return db.Model(&Copy{}).Where("copies.status = ? AND copies.rebuild = ? AND copies.failed = ?", entity.CopyStatus_COPY_STATUS_PENDING, false, false)
}

// pendingReads selects the candidates a Media still has to be read for.
func pendingReads(db *gorm.DB) *gorm.DB {
	return db.Model(&Copy{}).Where("copies.status = ? AND copies.held = ? AND copies.media_id <> 0", entity.CopyStatus_COPY_STATUS_PENDING, false)
}

// stagedFiles selects the files of copies whose output is complete and waits for its result alone. They need
// no other source, and the copy the output came from stays with them until then.
func stagedFiles(db *gorm.DB) *gorm.DB {
	return db.Model(&File{}).Select("1").Where("files.item_id = copies.item_id AND files.output_stage >= ?", entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY)
}

// unplannedFiles returns the next unfinished files without a complete output that have no usable copy or are
// being rebuilt.
func unplannedFiles(ctx context.Context, db *gorm.DB, after int64) ([]File, error) {
	usable := usableCopy(db).Select("1").Where("copies.item_id = files.item_id")
	rebuilt := db.Model(&Copy{}).Select("1").Where("copies.item_id = files.item_id AND copies.status = ? AND copies.rebuild = ?", entity.CopyStatus_COPY_STATUS_PENDING, true)
	var files []File
	if err := db.WithContext(ctx).Where("item_id > ? AND output_stage < ? AND result_completed = ? AND result_failed = ? AND (NOT EXISTS (?) OR EXISTS (?))",
		after, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, false, false, usable, rebuilt).
		Order("item_id").Limit(batchSize).Find(&files).Error; err != nil {
		return nil, fmt.Errorf("query Restore files without a usable copy failed, %w", err)
	}
	return files, nil
}

// loadedMedia returns the Media the Job loads for usable copies.
func loadedMedia(ctx context.Context, db *gorm.DB) (map[int64]bool, error) {
	var ids []int64
	if err := usableCopy(db).WithContext(ctx).Distinct("media_id").Pluck("media_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("query pending Restore Media failed, %w", err)
	}
	loaded := make(map[int64]bool, len(ids))
	for _, id := range ids {
		loaded[id] = true
	}
	return loaded, nil
}

// neededMedia returns the Media a rebuild still has to read.
func neededMedia(rebuild *entity.RestoreRebuild) []int64 {
	var ids []int64
	for _, piece := range rebuild.Pieces {
		for _, source := range piece.Sources {
			if source.MediaId != 0 && !source.Held && !slices.Contains(ids, source.MediaId) {
				ids = append(ids, source.MediaId)
			}
		}
	}
	return ids
}

// isLost reports a member that was marked lost and that nobody has read since, which would have left a healthy
// copy.
func (p *rebuildPlanner) isLost(ctx context.Context, media *library.Media) (bool, error) {
	if !media.Profile.GetSeries().GetLost() {
		return false, nil
	}
	found, _, err := p.runner.exe.Lib().ListMediaPositionsByHealth(ctx, media.ID, library.RestoreCandidateHealth(false), "", 1)
	return len(found) == 0, err
}

// failLostCopies marks the pending copies on members that were marked lost since the Job chose them as known
// not to be usable, so that planning looks for something else.
func (p *rebuildPlanner) failLostCopies(ctx context.Context, db *gorm.DB) error {
	pending := db.WithContext(ctx).Model(&Copy{}).Where("status = ? AND rebuild = ? AND NOT EXISTS (?)",
		entity.CopyStatus_COPY_STATUS_PENDING, false, stagedFiles(db)).Session(&gorm.Session{})
	var ids []int64
	if err := pending.Distinct("media_id").Pluck("media_id", &ids).Error; err != nil {
		return fmt.Errorf("query pending Restore Media failed, %w", err)
	}

	// The Library knows which of the Media are lost.
	for _, id := range ids {
		media, err := p.mediaByID(ctx, id)
		if err != nil {
			return err
		}
		if media == nil {
			continue
		}
		lost, err := p.isLost(ctx, media)
		if err != nil {
			return err
		}
		if lost {
			p.lost = append(p.lost, id)
		}
	}
	if len(p.lost) == 0 {
		return nil
	}

	// They stay in the manifest until dropLostCopies, so that no interruption leaves a file without a row.
	if err := pending.Where("media_id IN ?", p.lost).Updates(map[string]any{
		"failed": true, "health_detail": &entity.RestoreCopyHealth{Status: entity.PositionHealth_POSITION_HEALTH_MISSING}}).Error; err != nil {
		return fmt.Errorf("mark the Restore copies on lost Media failed, %w", err)
	}
	return nil
}

// dropLostCopies takes the copies on lost members out of the manifest once their files have another
// candidate. A file without one is among those that planning returns, which end.
func (p *rebuildPlanner) dropLostCopies(ctx context.Context, db *gorm.DB) error {
	if len(p.lost) == 0 {
		return nil
	}
	other := db.Table("copies AS other").Select("1").Where("other.item_id = copies.item_id AND other.status = ? AND (other.rebuild = ? OR other.media_id NOT IN ?)",
		entity.CopyStatus_COPY_STATUS_PENDING, true, p.lost)
	if err := db.WithContext(ctx).Where("status = ? AND rebuild = ? AND media_id IN ? AND EXISTS (?) AND NOT EXISTS (?)",
		entity.CopyStatus_COPY_STATUS_PENDING, false, p.lost, other, stagedFiles(db)).Delete(&Copy{}).Error; err != nil {
		return fmt.Errorf("drop the Restore copies on lost Media failed, %w", err)
	}
	return nil
}

// suspectCopies notes the copies whose reads failed without deciding their health, so that their bytes
// rebuild another file only when nothing else does.
func (p *rebuildPlanner) suspectCopies(ctx context.Context, db *gorm.DB) error {
	for after, more := int64(0), true; more; {
		var copies []Copy
		if err := db.WithContext(ctx).Where("id > ? AND status = ? AND failed = ? AND health_detail IS NULL", after, entity.CopyStatus_COPY_STATUS_PENDING, true).
			Order("id").Limit(batchSize).Find(&copies).Error; err != nil {
			return fmt.Errorf("query failed Restore copies failed, %w", err)
		}
		more = len(copies) == batchSize
		for _, copy := range copies {
			after = copy.ID
			member, err := p.mediaByID(ctx, copy.MediaID)
			if err != nil {
				return err
			}
			if member == nil || member.SeriesID == nil || copy.PlacementDetail == nil {
				continue
			}
			start, stored, known := storedRange(member, copy.PlacementDetail.StorageMetadata, copy.PlacementDetail.StoredSize)
			if !known {
				continue
			}
			series, err := p.view(ctx, *member.SeriesID)
			if err != nil {
				return err
			}
			if series == nil {
				continue
			}
			pieces, err := series.cut(member, start, stored)
			if err != nil {
				return err
			}
			for _, piece := range pieces {
				key := shardKey{series: *member.SeriesID, group: piece.Group, number: piece.SeriesNumber, index: piece.Index}
				p.suspect.add(shardPlace{shard: key, mediaID: member.ID}, piece.Offset, piece.Offset+piece.Length)
			}
		}
	}
	return nil
}

// plan keeps the rebuild of a file or finds one. What failed without deciding its health is read
// again only when nothing else gives the file.
func (p *rebuildPlanner) plan(ctx context.Context, file *File) (kept *entity.RestoreRebuild, found *plannedRebuild, reason, err error) {
	if file.Rebuild.GetFailed() {
		return nil, nil, errRebuildDiffers, nil
	}
	if len(file.Selected.GetSignature()) == 0 {
		return nil, nil, errNoSeriesCopy, nil
	}
	for _, retry := range []bool{false, true} {
		if file.Rebuild != nil {
			kept := proto.Clone(file.Rebuild).(*entity.RestoreRebuild)
			p.runner.checkResult(file.ItemID, kept)
			ok, err := p.renew(ctx, kept, retry)
			if err != nil || ok {
				return kept, nil, nil, err
			}
		}
		if found, reason, err = p.prepare(ctx, file.Selected.GetSignature(), retry); err != nil || found != nil {
			return nil, found, nil, err
		}
	}
	return nil, nil, reason, nil
}

// checkResult forgets an intermediate result that is gone or incomplete.
func (a *jobRestoreRunner) checkResult(itemID int64, rebuild *entity.RestoreRebuild) {
	if rebuild.Generation == 0 {
		return
	}
	path := filepath.Join(a.exe.RestoreScratch(a.job.ID), resultName(itemID, rebuild.Generation))
	if info, err := os.Stat(path); err != nil || info.Size() != rebuild.StoredSize {
		dropResult(rebuild)
	}
}

// dropResult makes a rebuild start again.
func dropResult(rebuild *entity.RestoreRebuild) {
	rebuild.Generation = 0
	for _, piece := range rebuild.Pieces {
		for _, source := range piece.Sources {
			source.Held = false
		}
	}
}

// withoutRebuild removes the rebuild of a file that cannot be rebuilt and reports whether copies are left
// to try: one whose read failed, or, when the Job allows them, the copies known to be damaged, but none on a
// lost member.
func (a *jobRestoreRunner) withoutRebuild(ctx context.Context, db *gorm.DB, planner *rebuildPlanner, file *File) (bool, error) {
	if a.allowDamaged {
		if _, err := a.addCopies(ctx, db, make(map[int64]bool), []*File{file}, true); err != nil {
			return false, err
		}
	}
	var left []int64
	if err := db.WithContext(ctx).Model(&Copy{}).Where("item_id = ? AND status = ? AND rebuild = ?", file.ItemID, entity.CopyStatus_COPY_STATUS_PENDING, false).
		Pluck("media_id", &left).Error; err != nil {
		return false, err
	}
	left = slices.DeleteFunc(left, func(mediaID int64) bool { return slices.Contains(planner.lost, mediaID) })
	if len(left) == 0 || file.Rebuild == nil {
		return len(left) > 0, nil
	}

	// A rebuild that failed stays recorded as such, so that it is not planned again.
	var rebuild *entity.RestoreRebuild
	if file.Rebuild.Failed {
		rebuild = file.Rebuild
	}
	return true, planner.save(ctx, db, []savedRebuild{{itemID: file.ItemID, rebuild: rebuild}})
}

// savedRebuild is the rebuild to record for a file; nil records none.
type savedRebuild struct {
	itemID  int64
	rebuild *entity.RestoreRebuild
}

// save records rebuilds together with one candidate for each Media they read, or a single one without a
// Media. They replace the copies whose recorded health is bad; a copy whose read failed without deciding
// its health stays beside them.
func (p *rebuildPlanner) save(ctx context.Context, db *gorm.DB, files []savedRebuild) error {
	if len(files) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(files))
	var rows []*Copy
	frozen := make(map[int64]*Media)
	for _, file := range files {
		ids = append(ids, file.itemID)
		if file.rebuild == nil || file.rebuild.Failed {
			continue
		}
		candidates, err := p.candidates(ctx, file)
		if err != nil {
			return err
		}
		for _, row := range candidates {
			if row.MediaID == 0 || frozen[row.MediaID] != nil {
				continue
			}
			member, err := p.mediaByID(ctx, row.MediaID)
			if err != nil {
				return err
			}
			if member == nil {
				return fmt.Errorf("Media %d of a Restore rebuild was deleted while it was planned", row.MediaID)
			}
			frozen[row.MediaID] = freezeMedia(member)
		}
		rows = append(rows, candidates...)
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		replaced := tx.Where("item_id IN ? AND status = ?", ids, entity.CopyStatus_COPY_STATUS_PENDING)
		if len(rows) > 0 {
			replaced = replaced.Where("rebuild = ? OR (failed = ? AND health_detail IS NOT NULL)", true, true)
		} else {
			replaced = replaced.Where("rebuild = ?", true)
		}
		if err := replaced.Delete(&Copy{}).Error; err != nil {
			return fmt.Errorf("replace Restore candidates failed, %w", err)
		}
		for _, file := range files {
			if err := tx.Model(&File{}).Where("item_id = ?", file.itemID).Update("rebuild", file.rebuild).Error; err != nil {
				return fmt.Errorf("record a Restore rebuild failed, item_id=%d, %w", file.itemID, err)
			}
		}
		for _, media := range frozen {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(media).Error; err != nil {
				return fmt.Errorf("record the Media of a Restore rebuild failed, %w", err)
			}
		}
		if len(rows) == 0 {
			return nil
		}
		return tx.CreateInBatches(rows, batchSize).Error
	})
}

// candidates returns the manifest rows of one rebuild, each in the storage order of what is left to read
// first. A Media that was deleted after it gave its part has no row.
func (p *rebuildPlanner) candidates(ctx context.Context, file savedRebuild) ([]*Copy, error) {
	var rows []*Copy
	for _, piece := range file.rebuild.Pieces {
		for _, source := range piece.Sources {
			if source.MediaId == 0 {
				continue
			}

			// Nothing is left to load of a held source, so its Media may be deleted.
			if source.Held {
				media, err := p.mediaByID(ctx, source.MediaId)
				if err != nil {
					return nil, err
				}
				if media == nil {
					continue
				}
			}

			// The sources on one Media share its row.
			index := slices.IndexFunc(rows, func(row *Copy) bool { return row.MediaID == source.MediaId })
			if index < 0 {
				index = len(rows)
				rows = append(rows, &Copy{ItemID: file.itemID, MediaID: source.MediaId, Status: entity.CopyStatus_COPY_STATUS_PENDING,
					Rebuild: true, Held: true, PlacementOrder: []byte{}, PlacementPath: file.rebuild.MediaPath})
			}
			if source.Held {
				continue
			}

			// The row is read where its first source lies.
			row := rows[index]
			row.Held = false
			order, err := p.storageOrder(ctx, sourceKey(file.rebuild, piece, source), piece.Offset, source.Length)
			if err != nil {
				return nil, err
			}
			if len(row.PlacementOrder) == 0 || bytes.Compare(order, row.PlacementOrder) < 0 {
				row.PlacementOrder = order
			}
		}
	}
	if len(rows) == 0 {
		rows = append(rows, &Copy{ItemID: file.itemID, Status: entity.CopyStatus_COPY_STATUS_PENDING, Rebuild: true,
			PlacementOrder: []byte{}, PlacementPath: file.rebuild.MediaPath})
	}
	return rows, nil
}

// storageOrder returns the order key of a part of a shard among everything read from its Media.
func (p *rebuildPlanner) storageOrder(ctx context.Context, key shardKey, offset, length int64) ([]byte, error) {
	series, err := p.view(ctx, key.series)
	if err != nil {
		return nil, err
	}
	var place *entity.SeriesPlace
	if key.number != 0 {
		pieces, err := series.Member(key.number).Profile.GetSeries().DataAreaRange(int64(key.index-1)*series.Params().ShardSize+offset, length)
		if err != nil {
			return nil, err
		}
		place, offset = pieces[0].Place, pieces[0].Offset
	} else {
		for _, record := range series.Parity(key.group) {
			if record.ShardIndex == int(key.index) {
				place = record.Place
			}
		}
	}

	// On a Media with files the parity shards, in group order, come before the data objects.
	if path := place.GetPath(); path != "" {
		if key.number == 0 {
			return orderKey(0, key.group, offset), nil
		}
		return entity.TarStorageOrder(&entity.TarMetadata{ObjectPath: path, OffsetBytes: uint64(offset)}), nil
	}
	return entity.TarStorageOrder(&entity.TarMetadata{TapeFile: place.GetTapeFile(), OffsetBytes: place.GetOffsetBytes() + uint64(offset)}), nil
}

func freezeMedia(media *library.Media) *Media {
	return &Media{ID: media.ID, Identity: media.Identity, Profile: proto.Clone(media.Profile).(*entity.MediaProfile)}
}

// canRebuild reports whether a version can still be had whole from a Media series, which comes before
// keeping a damaged output.
func (a *jobRestoreRunner) canRebuild(ctx context.Context, copy *copyCandidate) (bool, error) {
	var file File
	if err := a.db.WithContext(ctx).First(&file, copy.ItemID).Error; err != nil {
		return false, err
	}
	if file.Rebuild.GetFailed() {
		return false, nil
	}
	found, _, err := a.newRebuildPlanner().prepare(ctx, copy.Signature, true)
	return found != nil, err
}

// settleRebuilds restores the pending files that need no Media, planning before when plan is set and
// again as long as that finds a source unreadable. Its first error is of single files, which stay as
// recorded; the second one ends the attempt.
func (a *jobRestoreRunner) settleRebuilds(ctx context.Context, plan bool) (failed, err error) {
	for {
		var lost []lostFile
		if plan {
			if lost, err = a.planRebuilds(ctx, a.db); err != nil {
				return nil, err
			}
			for _, file := range lost {
				if err := a.failFile(ctx, file); err != nil {
					return nil, err
				}
			}
		}
		a.replan.Store(false)
		copied, err := a.restoreFromScratch(ctx)
		if err != nil {
			return nil, err
		}
		if len(lost) > 0 {
			failed = errors.Join(failed, usertext.With(fmt.Errorf("%d files cannot be restored, FileVersion %d: %w", len(lost), lost[0].fileVersionID, lost[0].reason), "YATM cannot restore %d files, because no copy of them is usable. See the results of the Job.", len(lost)))
		}
		failed = errors.Join(failed, copied)
		if !a.replan.Load() {
			return failed, a.removeStaleResults(ctx)
		}
		plan = true
	}
}

// failFile ends a file that nothing restores.
func (a *jobRestoreRunner) failFile(ctx context.Context, file lostFile) error {
	message := fmt.Sprintf("Not restored: no usable copy, and %v", file.reason)
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// One row takes the place of the candidates and keeps the path of the copy the file was to come from.
		var last Copy
		if err := tx.Where("item_id = ?", file.itemID).Order("id DESC").Limit(1).Find(&last).Error; err != nil {
			return err
		}
		if err := tx.Where("item_id = ?", file.itemID).Delete(&Copy{}).Error; err != nil {
			return err
		}
		if err := tx.Create(&Copy{ItemID: file.itemID, Status: entity.CopyStatus_COPY_STATUS_COMPLETED, Rebuild: true,
			PlacementOrder: []byte{}, PlacementPath: last.PlacementPath}).Error; err != nil {
			return err
		}
		if err := tx.Model(&File{}).Where("item_id = ?", file.itemID).
			Updates(map[string]any{"result_failed": true, "result_detail": &entity.RestoreResultDetail{Message: message}}).Error; err != nil {
			return err
		}
		return completeWhenSettled(tx)
	}); err != nil {
		return fmt.Errorf("record an unrestorable file failed, item_id=%d, %w", file.itemID, err)
	}
	a.advanceSummary(restoreSummary{pending: -1, failed: 1})
	a.logger.WithContext(ctx).WithError(file.reason).Warnf("FileVersion %d cannot be restored", file.fileVersionID)
	return nil
}

// restoreFromScratch reads the files that need no Media any more out of the scratch directories.
func (a *jobRestoreRunner) restoreFromScratch(ctx context.Context) (failed, err error) {
	rows, err := a.loadReadyRows(ctx, 0, 1)
	if err != nil || len(rows) == 0 {
		return nil, err
	}

	// The files are progress of their own, counted from what is completed.
	if a.Phase() != restoreOperation.CopyPhase {
		if err := a.state.Transition(executor.MediaOperationCopying); err != nil {
			return nil, err
		}
	}
	a.startProgress(0)
	defer a.progress.Drop()
	a.tracker = executor.NewTracker()
	if failed, err = a.runCopy(ctx, &copyItems{runner: a, mediaID: scratchMediaID, prepared: true}, media.Capabilities{Read: media.AccessSequential}); err != nil {
		return nil, err
	}
	return errors.Join(failed, a.finalizeOutputs(ctx, scratchMediaID)), nil
}

// loadReadyRows returns one candidate of each pending file whose rebuild has everything but what the
// scratch directories hold, in candidate order after a candidate.
func (a *jobRestoreRunner) loadReadyRows(ctx context.Context, after int64, limit int) ([]*Copy, error) {
	missing := a.db.Table("copies AS other").Select("1").
		Where("other.item_id = copies.item_id AND other.rebuild = ? AND (other.id < copies.id OR (other.held = ? AND other.media_id <> 0))", true, false)
	var rows []*Copy
	if err := a.db.WithContext(ctx).Where("id > ? AND status = ? AND rebuild = ? AND NOT EXISTS (?)", after, entity.CopyStatus_COPY_STATUS_PENDING, true, missing).
		Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query Restore files that need no Media failed, %w", err)
	}
	return rows, nil
}

// contribution adds what the loaded Media holds of a rebuild to the intermediate result, as the next
// generation of its file.
func (s *copyItems) contribution(copy *copyCandidate) *copyJob {
	source := &rebuildSource{reader: s.sources, itemID: copy.ItemID, rebuild: copy.rebuild,
		adds: func(source *entity.RestoreRebuildSource) bool { return !source.Held && source.MediaId == s.mediaID }}
	return &copyJob{
		BoundSource: media.NewBoundSource(copy.MediaPath, media.SourceRef{Content: source}, nil, copy.rebuild.StoredSize, nil),
		target:      filepath.Join(s.results, resultName(copy.ItemID, copy.rebuild.Generation+1)), copy: copy, rebuild: source,
	}
}

// contributes reports a job that writes an intermediate result instead of the file.
func (j *copyJob) contributes() bool { return j.rebuild != nil && j.copy.MediaID != scratchMediaID }

// rebuiltSource reads a file out of its rebuilt bytes, whose remaining sources are in the scratch
// directories.
func (s *copyItems) rebuiltSource(copy *copyCandidate) (*rebuildSource, media.SourceRef) {
	source := &rebuildSource{reader: s.sources, itemID: copy.ItemID, rebuild: copy.rebuild,
		adds: func(source *entity.RestoreRebuildSource) bool { return !source.Held }}
	return source, media.NewMemberSource(copy.MediaPath, copy.rebuild.StoredSize, source.stream)
}

// contributionBytes returns the bytes of the intermediate results that reading a Media writes and the free
// space that takes: a file's first one needs its size, and a later one replaces the one before it.
func (a *jobRestoreRunner) contributionBytes(ctx context.Context, mediaID int64) (written, need int64, err error) {
	var replaced, largest int64
	for after, more := int64(0), true; more; {
		var rows []*Copy
		if err := pendingReads(a.db).WithContext(ctx).Where("media_id = ? AND rebuild = ? AND id > ?", mediaID, true, after).
			Order("id").Limit(batchSize).Find(&rows).Error; err != nil {
			return 0, 0, err
		}
		more = len(rows) == batchSize
		candidates, err := a.copyCandidates(ctx, rows)
		if err != nil {
			return 0, 0, err
		}
		for _, candidate := range candidates {
			after = candidate.ID
			size := candidate.rebuild.StoredSize
			written += size
			if candidate.rebuild.Generation == 0 {
				need += size
				continue
			}
			replaced, largest = replaced+size, max(largest, size)
		}
	}
	return written, need + min(replaced, largest+resultOverlap), nil
}

// holdSources records that the written intermediate results hold what the loaded Media added. Each result
// is durable before the Job database names it, and the one it replaces goes only after that, so a
// crash leaves the recorded one whole and no source is ever added twice.
func (a *jobRestoreRunner) holdSources(ctx context.Context, jobs []*copyJob) error {
	if len(jobs) == 0 {
		return nil
	}
	for _, job := range jobs {
		if err := syncFile(job.target); err != nil {
			return fmt.Errorf("sync an intermediate result failed, %w", err)
		}
	}
	if err := parity.SyncDirectory(filepath.Dir(jobs[0].target)); err != nil {
		return err
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, job := range jobs {
			next := proto.Clone(job.copy.rebuild).(*entity.RestoreRebuild)
			next.Generation++
			for _, piece := range next.Pieces {
				for _, source := range piece.Sources {
					source.Held = source.Held || job.rebuild.adds(source)
				}
			}
			if err := tx.Model(&File{}).Where("item_id = ?", job.copy.ItemID).Update("rebuild", next).Error; err != nil {
				return err
			}
			if err := tx.Model(&Copy{}).Where("id = ?", job.copy.ID).Update("held", true).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("record intermediate results failed, %w", err)
	}
	for _, job := range jobs {
		a.logger.WithContext(ctx).Infof("rebuild source added, media_path=%q size=%d", job.copy.MediaPath, job.copy.rebuild.StoredSize)
		if job.copy.rebuild.Generation == 0 {
			continue
		}
		replaced := filepath.Join(filepath.Dir(job.target), resultName(job.copy.ItemID, job.copy.rebuild.Generation))
		if err := os.Remove(replaced); err != nil && !errors.Is(err, fs.ErrNotExist) {
			a.logger.WithContext(ctx).WithError(err).Warn("remove a replaced intermediate result failed")
		}
	}
	return nil
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// removeStaleResults removes the intermediate results the Job database does not name, those of finished
// files included, and the directory with the last one.
func (a *jobRestoreRunner) removeStaleResults(ctx context.Context) error {
	directory := a.exe.RestoreScratch(a.job.ID)
	if directory == "" {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list intermediate results failed, %w", err)
	}

	// Name what unfinished files still need.
	current := make(map[string]bool)
	for after, more := int64(0), true; more; {
		var files []File
		if err := a.db.WithContext(ctx).Where("item_id > ? AND rebuild IS NOT NULL AND result_completed = ? AND result_failed = ?", after, false, false).
			Order("item_id").Limit(batchSize).Find(&files).Error; err != nil {
			return err
		}
		more = len(files) == batchSize
		for _, file := range files {
			after = file.ItemID
			current[resultName(file.ItemID, file.Rebuild.Generation)] = true
		}
	}
	left := 0
	for _, entry := range entries {
		if current[entry.Name()] {
			left++
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove a stale intermediate result failed, %w", err)
		}
	}
	if left > 0 {
		return nil
	}
	return os.Remove(directory)
}

// rebuildFailed settles a failed step of a rebuild: another source replaces the one that could not be
// read, and bytes that are not the copy end the rebuild. A failure of the target changes nothing.
func (a *jobRestoreRunner) rebuildFailed(ctx context.Context, job *copyJob, cause error) error {
	failure := job.rebuild.failure
	differs := failure == nil && !job.contributes() && (errors.Is(cause, errRebuildDiffers) || media.IsDecodeFailure(cause))
	if failure == nil && !differs {
		return nil
	}
	if failure != nil && !failure.result {
		a.noteUnreadable(failure)
		return nil
	}

	// Record the end of the rebuild, or that it starts again without the unreadable intermediate result.
	rebuild := proto.Clone(job.copy.rebuild).(*entity.RestoreRebuild)
	dropResult(rebuild)
	rebuild.Failed = differs
	if err := a.db.WithContext(ctx).Model(&File{}).Where("item_id = ?", job.copy.ItemID).Update("rebuild", rebuild).Error; err != nil {
		return err
	}
	a.replan.Store(true)
	return nil
}

// noteUnreadable keeps what could not be read out of the next planning. A failure on Media counts only
// once the read session finalized.
func (a *jobRestoreRunner) noteUnreadable(failure *shardFailure) {
	a.lock.Lock()
	defer a.lock.Unlock()
	if failure.mediaID != 0 {
		a.mediaFailures = append(a.mediaFailures, failure)
		return
	}
	known := a.unreadable
	if _, decided := failedHealth(failure.err); !decided && media.IsReadIOError(failure.err) {
		known = a.undecided
	}
	if known.overlaps(failure.shardPlace, failure.from, failure.to) {
		// Planning came back to it for want of anything else.
		return
	}
	known.add(failure.shardPlace, failure.from, failure.to)
	a.replan.Store(true)
}

// publishSourceHealth records what reading rebuild sources showed: the health of a parity shard, and of
// the copies in a part of a data area, where a failure decides it.
func (a *jobRestoreRunner) publishSourceHealth(ctx context.Context, stored *library.Media, finalized bool) error {
	a.lock.Lock()
	failures := a.mediaFailures
	a.mediaFailures = nil
	a.lock.Unlock()
	if !finalized {
		return nil
	}

	var bad []badRange
	for _, failure := range failures {
		health, decided := failedHealth(failure.err)
		if !decided {
			a.undecided.add(failure.shardPlace, failure.from, failure.to)
			continue
		}
		a.unreadable.add(failure.shardPlace, failure.from, failure.to)
		if failure.shard.number != 0 {
			series, err := a.exe.Lib().GetSeries(ctx, failure.shard.series)
			if err != nil {
				return err
			}
			start := int64(failure.shard.index-1) * series.Params().ShardSize
			bad = append(bad, badRange{from: start + failure.from, to: start + failure.to, health: health, checkedAtNS: failure.checkedAtNS})
			continue
		}
		records, err := a.exe.Lib().ListParityShards(ctx, library.ParityShardFilter{SeriesID: failure.shard.series, Group: &failure.shard.group})
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.ShardIndex != int(failure.shard.index) {
				continue
			}
			if err := a.exe.Lib().SetParityShardHealth(ctx, record.ID, health, failure.checkedAtNS, a.job.ID); err != nil {
				return err
			}
		}
	}
	if len(bad) == 0 {
		return nil
	}

	// The Library finds a copy by its path, not by its place, so go through the member's copies once.
	for after, more := "", true; more; {
		positions, err := a.exe.Lib().ListMediaFilePositions(ctx, stored.ID, after, 1000)
		if err != nil {
			return err
		}
		more = len(positions) == 1000
		for _, position := range positions {
			after = position.Path
			start, length, known := storedRange(stored, position.StorageMetadata, position.StoredSize)
			index := slices.IndexFunc(bad, func(r badRange) bool { return r.from < start+length && start < r.to })
			if !known || index < 0 || !library.PositionRestoreEligible(position.HealthStatus) {
				continue
			}
			if err := a.exe.Lib().PublishPositionHealth(ctx, &library.PositionHealthObservation{
				PositionID: position.ID, Health: bad[index].health, CheckedAtNS: bad[index].checkedAtNS, JobID: a.job.ID,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// badRange is a part of a data area whose read failed.
type badRange struct {
	from, to    int64
	health      entity.PositionHealth
	checkedAtNS int64
}

// failedHealth returns the health a failed read shows; decided is false for a failure that also a drive
// or its connection can cause.
func failedHealth(err error) (health entity.PositionHealth, decided bool) {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return entity.PositionHealth_POSITION_HEALTH_MISSING, true
	case errors.Is(err, os.ErrPermission), media.IsDecodeFailure(err):
		// A copy whose stored bytes do not decode is unreadable, as a Scan marks it.
		return entity.PositionHealth_POSITION_HEALTH_UNREADABLE, true
	default:
		return entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED, false
	}
}

// copyFailure returns the item or target error of a result, nil for a finished one.
func copyFailure(result transfer.Result) error {
	if result.Err != nil {
		return result.Err
	}
	for _, target := range result.Targets {
		if target.Err != nil {
			return target.Err
		}
	}
	return nil
}

// startProgress counts from what is completed; extra is the work this run does besides whole files.
func (a *jobRestoreRunner) startProgress(extra int64) {
	a.progress.Drop()
	total, _ := a.progressTotals()
	progress := a.progress.Get()
	progress.SetGlobalTotal(total.Bytes+extra, total.Files)
	progress.StartSession()
	a.contributed.Store(0)
	a.lock.Lock()
	a.stageKey = progress.StagePrefix()
	a.lock.Unlock()
}

// restoreSourceOf tells where the content of a candidate comes from.
func restoreSourceOf(copy *Copy, rebuild *entity.RestoreRebuild) entity.RestoreSource {
	switch {
	case !copy.Rebuild:
		return entity.RestoreSource_RESTORE_SOURCE_COPY
	case rebuild == nil:
		return entity.RestoreSource_RESTORE_SOURCE_SERIES
	}

	// Only the raw copy gives every piece out of the piece's own shard.
	for _, piece := range rebuild.Pieces {
		for _, source := range piece.Sources {
			if source.SeriesNumber != piece.SeriesNumber || source.Index != piece.Index {
				return entity.RestoreSource_RESTORE_SOURCE_SERIES
			}
		}
	}
	return entity.RestoreSource_RESTORE_SOURCE_SCRATCH
}
