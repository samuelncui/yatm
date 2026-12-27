package archive

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"gorm.io/gorm"
)

// closingItem returns the manifest row of a parity shard that closing Media number holds, from 1.
func closingItem(number int, shard executor.ClosingShard) *Item {
	return &Item{
		Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: shard.PayloadBytes, TargetPath: fmt.Sprintf("%03d/%019d", number, shard.Group),
		ParityShard: &entity.ArchiveParityShard{Group: int64(shard.Group), Index: uint32(shard.Index), ClosingMedia: uint32(number)},
	}
}

func (i *Item) parityShard() parity.ParityShard {
	return parity.ParityShard{Group: int(i.ParityShard.Group), Index: int(i.ParityShard.Index)}
}

// applyClosing builds the manifest of a Job that closes a Media series: the parity shards no Media holds
// yet. When closing Media hold them all, it closes the series and reports that.
func (a *jobArchiveRunner) applyClosing(ctx context.Context, seriesID int64) (closed bool, err error) {
	if err := a.resetManifest(ctx); err != nil {
		return false, err
	}
	media, err := a.exe.ClosingShards(ctx, seriesID)
	if err != nil {
		return false, err
	}
	next, err := a.syncClosing(ctx, seriesID, media)
	if err != nil {
		return false, err
	}
	if next != 0 {
		a.logger.WithContext(ctx).Infof("Media series is closed by writing closing Media, series_id=%d next_closing_media=%d. "+
			"Once the first of them is started, its parity is computed without further data and the series takes no data member any more",
			seriesID, next)
		return false, nil
	}
	hold, err := a.exe.HoldSeries(ctx, a.job.ID, seriesID)
	if err != nil {
		return false, err
	}
	return true, hold.Close(ctx)
}

// syncClosing makes the manifest agree with the Library: a parity shard that a closing Media holds is
// submitted with that Media, and media, what the series still has to write, is pending. A pending shard
// that a data member took over, written after the Job was created, leaves the manifest. It returns the
// closing Media to write next, 0 when none is left.
func (a *jobArchiveRunner) syncClosing(ctx context.Context, seriesID int64, media [][]executor.ClosingShard) (int, error) {
	// Read what closing Media hold, and what the manifest expects.
	members, err := a.exe.Lib().ListSeriesMembers(ctx, seriesID)
	if err != nil {
		return 0, err
	}
	written := make(map[parity.ParityShard]*library.ParityShard)
	for _, member := range members {
		if !member.Profile.GetSeries().GetClosing() {
			continue
		}
		shards, err := a.exe.Lib().ListParityShards(ctx, library.ParityShardFilter{MediaID: member.ID})
		if err != nil {
			return 0, err
		}
		for _, shard := range shards {
			written[parity.ParityShard{Group: int(shard.GroupNumber), Index: shard.ShardIndex}] = shard
		}
	}
	next, wanted := 0, make(map[string]*Item)
	var missing []*Item
	for index := range media {
		for _, shard := range media[index] {
			item := closingItem(index+1, shard)
			wanted[item.TargetPath], missing = item, append(missing, item)
			if next == 0 {
				next = index + 1
			}
		}
	}

	// Settle, resize or drop each pending row, then add the missing ones.
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var pending []*Item
		if err := tx.Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Find(&pending).Error; err != nil {
			return err
		}
		for _, item := range pending {
			row := tx.Model(&Item{}).Where("id = ?", item.ID)
			want := wanted[item.TargetPath]
			missing = slices.DeleteFunc(missing, func(other *Item) bool { return other == want })
			switch shard := written[item.parityShard()]; {
			case shard != nil:
				err = row.Updates(map[string]any{
					"status": entity.CopyStatus_COPY_STATUS_SUBMITTED, "media_id": shard.MediaID, "size": shard.PayloadBytes,
				}).Error
			case want != nil:
				err = row.Update("size", want.Size).Error
			default:
				err = row.Delete(&Item{}).Error
			}
			if err != nil {
				return err
			}
		}
		if len(missing) == 0 {
			return nil
		}
		return tx.CreateInBatches(missing, batchSize).Error
	})
	if err != nil {
		return 0, fmt.Errorf("record the parity shards that close a Media series failed, series_id=%d, %w", seriesID, err)
	}
	a.progress.Drop()
	return next, nil
}

// writeClosingMedia writes the next closing Media of the series this Job closes: a new Media whose parity
// area holds that Media's parity shards, and no data. After the last one it closes the series and
// completes the Job.
func (a *jobArchiveRunner) writeClosingMedia(ctx context.Context, target *entity.ArchiveMediaTarget, seriesID int64) (returnErr error) {
	record := a.mediaRecord(target)
	defer a.recordOutcome(ctx, &record, &returnErr)
	member := &memberWrite{runner: a, closing: true}
	defer member.close()

	// A stop between the end of the series and that of this Job leaves nothing but the Job to settle.
	series, err := a.exe.Lib().GetSeries(ctx, seriesID)
	if err != nil {
		return err
	}
	if series.ClosedAtNS != nil {
		return a.completeClosing(ctx, seriesID)
	}

	// Closing begins: the series takes no data member any more, so what is left to write is final.
	if member.hold, err = a.exe.HoldSeries(ctx, a.job.ID, seriesID); err != nil {
		return err
	}
	shards, err := member.hold.StartClosing(ctx)
	if err != nil {
		return err
	}
	next, err := a.syncClosingFromLibrary(ctx, seriesID)
	if err != nil {
		return err
	}
	if next == 0 {
		return a.closeSeries(ctx, member.hold)
	}

	// Compute without a device, then write the Media.
	if err := member.wait(ctx, executor.MediaOperationComputingParity, entity.JobPhase_JOB_PHASE_COMPUTING_PARITY, shards[next-1]); err != nil {
		return err
	}
	writeErr := a.writeClosingMember(ctx, target, member, shards[next-1], &record)

	// Whatever ended the write, a registered Media holds its parity shards.
	if member.media == nil {
		return writeErr
	}
	cleanupCtx := context.WithoutCancel(ctx)
	next, err = a.syncClosingFromLibrary(cleanupCtx, seriesID)
	if err == nil && next == 0 {
		err = a.closeSeries(cleanupCtx, member.hold)
	}
	return errors.Join(writeErr, err)
}

// writeClosingMember writes and registers one closing Media.
func (a *jobArchiveRunner) writeClosingMember(
	ctx context.Context, target *entity.ArchiveMediaTarget, member *memberWrite, shards []parity.ParityShard, record *executor.MediaRecord,
) error {
	// It follows the last member, a data member or the closing Media before it.
	members, err := a.exe.Lib().ListSeriesMembers(ctx, member.hold.Series.ID)
	if err != nil {
		return err
	}
	series, err := member.newMember(ctx, *members[len(members)-1].SeriesNumber+1, shards)
	if err != nil {
		return err
	}
	session, err := a.exe.OpenWriteSession(ctx, a.job.ID, a.logger, a.state.MediaWait, target,
		func(attempt *mediapkg.Attempt) { attempt.Series, attempt.TapeWritten = series, a.tapeWrite.Store })
	if err != nil && member.media == nil {
		return err
	}

	// Some kinds hold the parity shards safely only once they are finalized. A cancellation before that
	// leaves an unregistered Media.
	member.enterWriting()
	transitionErr := a.state.Transition(executor.MediaOperationFinalizingMedia)
	if err == nil {
		member.warn(ctx, session.Media())
		var result *mediapkg.WriteResult
		if result, err = session.Finalize(context.WithoutCancel(ctx), ctx.Err()); result != nil && result.ReadBack != nil {
			_, readBackErr := result.ReadBack.Finalize(context.WithoutCancel(ctx), nil)
			err = errors.Join(err, readBackErr)
		}
	}
	if media := member.media; media != nil {
		record.Identity, record.Name, record.MediaID = media.Identity, media.Name, media.ID
		for _, shard := range member.parity {
			record.Files, record.Bytes = record.Files+1, record.Bytes+shard.Size()
		}
	}
	return errors.Join(err, transitionErr)
}

func (a *jobArchiveRunner) syncClosingFromLibrary(ctx context.Context, seriesID int64) (int, error) {
	media, err := a.exe.ClosingShards(ctx, seriesID)
	if err != nil {
		return 0, err
	}
	return a.syncClosing(ctx, seriesID, media)
}

// closeSeries closes a series whose closing Media hold every parity shard and completes the Job.
func (a *jobArchiveRunner) closeSeries(ctx context.Context, hold *executor.SeriesHold) error {
	if err := hold.Close(ctx); err != nil {
		return err
	}
	a.logger.WithContext(ctx).Infof("Media series closed, series_id=%d", hold.Series.ID)
	return a.completeClosing(ctx, hold.Series.ID)
}

// completeClosing completes the Job of a closed series, whose manifest has nothing left to write.
func (a *jobArchiveRunner) completeClosing(ctx context.Context, seriesID int64) error {
	if _, err := a.syncClosing(ctx, seriesID, nil); err != nil {
		return err
	}
	return a.db.WithContext(ctx).Transaction(completeSettledJob)
}

// nextClosingMedia returns the closing Media that the Job writes next, 0 when none is left.
func (a *jobArchiveRunner) nextClosingMedia(ctx context.Context) (uint32, error) {
	var items []*Item
	if err := a.db.WithContext(ctx).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Order("target_path").Limit(1).Find(&items).Error; err != nil {
		return 0, fmt.Errorf("query the next closing Media failed, %w", err)
	}
	if len(items) == 0 {
		return 0, nil
	}
	return items[0].ParityShard.GetClosingMedia(), nil
}
