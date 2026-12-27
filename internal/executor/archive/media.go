package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-multierror"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const (
	archiveMediaCheckpointEvent = "archive_media_checkpoint"
	archiveMediaNoSpaceReason   = "no_space"
)

func (a *jobArchiveRunner) archiveMedia(ctx context.Context, target *entity.ArchiveMediaTarget) error {
	// A write of a Media series member keeps its local copies open until the operation ends.
	member := &memberWrite{runner: a}
	defer member.close()
	session, err := a.openWriteSession(ctx, target, member)
	if err != nil {
		// This failure ends the Media operation, so record it here; only a new member may be registered.
		record := a.mediaRecord(target)
		if member.media != nil {
			record.MediaID = member.media.ID
		}
		a.recordMedia(ctx, record, err)
		return err
	}

	return a.archivePreparedMedia(ctx, target, session, member)
}

// openWriteSession opens the write of a target. A target that names a Media series starts its next
// member; an APPEND to a member continues it, which only the Backend's identification can tell.
func (a *jobArchiveRunner) openWriteSession(
	ctx context.Context, target *entity.ArchiveMediaTarget, member *memberWrite,
) (mediapkg.WriteSession, error) {
	// Discard candidates left by an interrupted earlier attempt before preparing the physical Media.
	if err := a.resetStagedItems(ctx); err != nil {
		return nil, err
	}
	var pending int64
	if err := a.db.WithContext(ctx).Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error; err != nil {
		return nil, fmt.Errorf("count pending Archive items failed, %w", err)
	}
	if pending == 0 {
		return nil, fmt.Errorf("Archive manifest has no pending items")
	}

	var series *mediapkg.SeriesWrite
	if target.SeriesId != nil {
		var err error
		if series, err = member.start(ctx, target); err != nil {
			return nil, err
		}
	}
	return a.exe.OpenWriteSession(ctx, a.job.ID, a.logger, a.state.MediaWait, target, func(attempt *mediapkg.Attempt) {
		attempt.Series, attempt.TapeWritten = series, a.tapeWrite.Store
		attempt.Continue = func(ctx context.Context, media *mediapkg.Descriptor) (*mediapkg.SeriesWrite, error) {
			return member.resume(ctx, target, media)
		}
	})
}

// mediaRecord starts the record of a write with what the target requests.
func (a *jobArchiveRunner) mediaRecord(target *entity.ArchiveMediaTarget) executor.MediaRecord {
	return executor.MediaRecord{
		Operation: "archive", Kind: target.GetKind(), Mode: target.GetMode(), Device: target.GetDevice(),
		Identity: target.GetIdentity(), Name: target.GetName(),
	}
}

// recordMedia appends the end of a Media operation after the operation's own context may be done.
func (a *jobArchiveRunner) recordMedia(ctx context.Context, record executor.MediaRecord, err error) {
	record.Err, record.TapeWrite = err, a.tapeWrite.Swap(nil)
	a.exe.RecordMedia(context.WithoutCancel(ctx), a.job.ID, a.logger, record)
	if record.MediaID != 0 {
		a.previousMedia.Store(record.MediaID)
	}
}

// recordOutcome records the end of a Media operation, whatever its outcome. The operation defers it
// directly: a panic is the operation's error, which is recorded and then continues.
func (a *jobArchiveRunner) recordOutcome(ctx context.Context, record *executor.MediaRecord, returnErr *error) {
	recovered := recover()
	if recovered != nil {
		*returnErr = fmt.Errorf("panic: %v", recovered)
	}
	a.recordMedia(ctx, *record, *returnErr)
	if recovered != nil {
		panic(recovered)
	}
}

// describeMedia records the Media an operation established.
func describeMedia(record *executor.MediaRecord, media *mediapkg.Descriptor) {
	if media != nil {
		record.Identity, record.Name, record.MediaID = media.Identity, media.Name, media.ID
	}
}

// archivePreparedMedia owns content execution, finalization and publication for one prepared Session.
// member is the write's part in a Media series, nil or its zero value outside one.
func (a *jobArchiveRunner) archivePreparedMedia(
	ctx context.Context, target *entity.ArchiveMediaTarget, session mediapkg.WriteSession, member *memberWrite,
) (returnErr error) {
	// Record what the attempt established: the target's request, then the prepared and finalized Media,
	// then the published one.
	record := a.mediaRecord(target)
	describeMedia(&record, session.Media())
	defer a.recordOutcome(ctx, &record, &returnErr)
	member.warn(ctx, session.Media())

	// Track this Media attempt independently until a Library commit publishes verified files. The
	// attempt identity is fixed here and shared by the sampling work path and the request path.
	progress := a.progress.Get()
	progress.StartSession()
	a.lock.Lock()
	a.stageKey = progress.StagePrefix()
	a.lock.Unlock()
	committed := false
	defer func() {
		if !committed {
			a.progress.Drop()
		}
	}()

	// Run the shared transfer stream and always advance to Backend finalization after copying stops.
	var skipped []skippedItem
	var fileErr error
	copyErr := a.state.Transition(executor.MediaOperationCopying)
	if copyErr == nil {
		skipped, fileErr, copyErr = a.copyArchiveItems(ctx, session)
		if transitionErr := a.state.Transition(executor.MediaOperationFinalizingMedia); transitionErr != nil {
			copyErr = errors.Join(copyErr, transitionErr)
		}
	}

	// Let the Backend establish the physical result without inheriting the operation deadline. It
	// sees why the stream stopped and whether the Media filled; a file's own failure joins the
	// attempt's error only afterwards, so it never interrupts the stream.
	cleanupCtx := context.WithoutCancel(ctx)
	result, finalizeErr := session.Finalize(cleanupCtx, errors.Join(copyErr, targetNoSpaceError(fileErr)))
	copyErr = errors.Join(copyErr, fileErr)
	if result != nil && result.Stop != nil && !errors.Is(copyErr, result.Stop) {
		copyErr = errors.Join(copyErr, result.Stop)
	}
	if result != nil {
		describeMedia(&record, result.Media)
	}
	noSpaceErr := unreportedNoSpace(copyErr)
	if errors.Is(finalizeErr, mediapkg.ErrFinalizeUnusable) || result == nil {
		resetErr := a.resetStagedItems(cleanupCtx)
		return errors.Join(copyErr, noSpaceErr, finalizeErr, resetErr)
	}
	reconcileErr := a.reconcileWriteResult(cleanupCtx, result)
	if errors.Is(reconcileErr, mediapkg.ErrFinalizeUnusable) {
		if result.ReadBack != nil {
			_, readBackErr := result.ReadBack.Finalize(cleanupCtx, reconcileErr)
			reconcileErr = errors.Join(reconcileErr, readBackErr)
		}
		return errors.Join(copyErr, noSpaceErr, finalizeErr, reconcileErr)
	}
	var checked time.Time
	var readBackErr error
	if result.ReadBack != nil {
		checked, readBackErr = a.readBackStaged(ctx, cleanupCtx, result.ReadBack)
	}
	terminationErr := errors.Join(copyErr, noSpaceErr, finalizeErr, reconcileErr, readBackErr)

	// A member records what its Media kept before the copies in it, so that no copy lies outside the
	// recorded data area. Without that record nothing is published.
	media, err := libraryMedia(result.Media)
	if err != nil {
		return errors.Join(terminationErr, err)
	}
	if member.active() {
		recorded, err := member.finish(cleanupCtx, result.DataObject, mediapkg.IsTargetNoSpace(copyErr))
		if err != nil {
			return errors.Join(terminationErr, err, a.resetStagedItems(cleanupCtx))
		}
		media = recorded
	}

	// Publish only the candidates retained by a usable finalization result; a FORMAT that publishes
	// no file registers no Media outside a series.
	stored, bytes, files, commitErr := a.commitStagedMedia(cleanupCtx, media, checked)
	if stored != nil {
		record.MediaID, record.Files, record.Bytes = stored.ID, files, bytes
	}
	// Settle the left-out items against the published Catalog, which now includes this attempt's copies.
	if commitErr == nil {
		mediaID := media.ID
		if stored != nil {
			mediaID = stored.ID
		}
		commitErr = a.settleSkipped(cleanupCtx, mediaID, skipped)
	}
	if commitErr == nil && files > 0 {
		progress.UpdateSessionCurrent(bytes, files)
		progress.CommitSession()
		committed = true
		a.logArchiveMediaNoSpaceCheckpoint(cleanupCtx, stored.ID, files, bytes, terminationErr)
	}
	return errors.Join(terminationErr, commitErr)
}

func (a *jobArchiveRunner) logArchiveMediaNoSpaceCheckpoint(
	ctx context.Context,
	mediaID, files, bytes int64,
	terminationErr error,
) {
	if !errors.Is(terminationErr, mediapkg.ErrTargetNoSpace) {
		return
	}
	a.logger.WithContext(ctx).
		WithError(terminationErr).
		WithField("event", archiveMediaCheckpointEvent).
		WithField("reason", archiveMediaNoSpaceReason).
		WithField("media_id", mediaID).
		WithField("files", files).
		WithField("bytes", bytes).
		Warn("Archive Media checkpoint committed")
}

func (a *jobArchiveRunner) commitStagedMedia(
	ctx context.Context,
	media *library.Media,
	checked time.Time,
) (*library.Media, int64, int64, error) {
	// Count verified staged items before publishing their Media facts.
	var files, bytes int64
	query := a.db.WithContext(ctx).Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_STAGED)
	if err := query.Count(&files).Error; err != nil {
		return nil, 0, 0, fmt.Errorf("count staged Archive items failed, %w", err)
	}
	if files == 0 {
		return media, 0, 0, nil
	}
	if err := query.Select("COALESCE(SUM(size), 0)").Scan(&bytes).Error; err != nil {
		return nil, 0, 0, fmt.Errorf("sum staged Archive bytes failed, %w", err)
	}

	// Publish the verified Media and make this Job searchable from its actual destination.
	stored, err := a.exe.Lib().CommitMedia(ctx, media, func(ctx context.Context, yield func(*library.MediaFile) error) error {
		return a.stagedMediaFiles(ctx, checked, yield)
	})
	if err != nil {
		err = fmt.Errorf("commit Archive Media failed, identity=%q, %w", media.Identity, err)
		// Committed batches keep the Media they created or extended, so its record names it, without
		// a count of the files they published.
		if media.ID != 0 {
			return media, 0, 0, err
		}
		return nil, 0, 0, err
	}

	// Advance submitted state only after successful Library publication.
	err = a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := recordArchivedContent(tx); err != nil {
			return err
		}
		if err := tx.Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_STAGED).
			Updates(map[string]any{
				"status": entity.CopyStatus_COPY_STATUS_SUBMITTED, "media_id": stored.ID, "result": nil,
			}).Error; err != nil {
			return fmt.Errorf("submit Archive items failed, %w", err)
		}
		return completeSettledJob(tx)
	})
	// The Library already published the files when the Job database submit fails, so report them too.
	return stored, bytes, files, err
}

// completeSettledJob completes the Job when no manifest item remains pending.
func completeSettledJob(tx *gorm.DB) error {
	var pending int64
	if err := tx.Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error; err != nil {
		return fmt.Errorf("count pending Archive items failed, %w", err)
	}
	if pending != 0 {
		return nil
	}
	// Completion moves the manifest position with the state: both describe the same Job.
	if err := executor.UpdateJobStatus(tx, entity.JobStatus_JOB_STATUS_READY, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return fmt.Errorf("complete Archive Job failed, %w", err)
	}
	return nil
}

// settleSkipped satisfies the items an attempt left out when the published Catalog confirms that
// mediaID holds their content or that it reached the target Media count; any other item stays
// PENDING, for example when the copy it relied on was not published. A satisfied item leaves the
// manifest: its File's version already follows the existing copies through covered-original
// reconciliation, and no later Media copies it.
func (a *jobArchiveRunner) settleSkipped(ctx context.Context, mediaID int64, skipped []skippedItem) error {
	var config Config
	if err := a.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return fmt.Errorf("read Archive config failed, %w", err)
	}
	target := config.Spec.GetTargetMediaCount()
	if target == 0 {
		return nil
	}

	// Classify the left-out items in bounded Catalog reads.
	var onMedia, reached []int64
	for start := 0; start < len(skipped); start += batchSize {
		page := skipped[start:min(start+batchSize, len(skipped))]
		signatures := make([][]byte, 0, len(page))
		for _, item := range page {
			signatures = append(signatures, item.signature)
		}
		content, err := a.exe.Lib().ContentMedia(ctx, signatures)
		if err != nil {
			return err
		}
		for _, item := range page {
			media := content[string(item.signature)]
			switch {
			case slices.Contains(media, mediaID):
				onMedia = append(onMedia, item.id)
			case len(media) >= int(target):
				reached = append(reached, item.id)
			}
		}
	}
	a.logger.WithContext(ctx).Infof("archive skipped files settled, media_id=%d target_media_count=%d skipped_already_on_media=%d skipped_target_reached=%d",
		mediaID, target, len(onMedia), len(reached))
	if len(onMedia)+len(reached) == 0 {
		return nil
	}

	// Remove the satisfied rows, count them and complete the Job together.
	err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ids := append(slices.Clone(onMedia), reached...)
		for start := 0; start < len(ids); start += batchSize {
			if err := tx.Where("id IN ? AND status = ?", ids[start:min(start+batchSize, len(ids))], entity.CopyStatus_COPY_STATUS_PENDING).
				Delete(&Item{}).Error; err != nil {
				return fmt.Errorf("settle skipped Archive items failed, %w", err)
			}
		}
		if err := tx.Model(&Config{}).Where("id = ?", 1).Updates(map[string]any{
			"skipped_already_on_media": gorm.Expr("skipped_already_on_media + ?", len(onMedia)),
			"skipped_target_reached":   gorm.Expr("skipped_target_reached + ?", len(reached)),
		}).Error; err != nil {
			return fmt.Errorf("record Archive skipped files failed, %w", err)
		}
		return completeSettledJob(tx)
	})
	if err != nil {
		return err
	}

	// The removed rows leave the manifest totals.
	var totalFiles, totalBytes int64
	if err := a.db.WithContext(ctx).Model(&Item{}).Select("count(id)", "coalesce(sum(size), 0)").Row().Scan(&totalFiles, &totalBytes); err != nil {
		return fmt.Errorf("query archive total progress failed, %w", err)
	}
	a.progress.Get().SetGlobalTotal(totalBytes, totalFiles)
	return nil
}

// recordArchivedContent keeps each submitted item's content facts as the copy read them, the same
// facts Library publication recorded, because the copy result itself is dropped at submission.
func recordArchivedContent(tx *gorm.DB) error {
	// Page by target path, the order that the status index has.
	var cursor string
	for {
		var items []*Item
		if err := tx.Where("status = ? AND target_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, cursor).
			Order("target_path").Limit(batchSize).Find(&items).Error; err != nil {
			return fmt.Errorf("query staged Archive items failed, %w", err)
		}
		if len(items) == 0 {
			return nil
		}
		for _, item := range items {
			cursor = item.TargetPath
			result := item.Result
			if item.Data == nil || result == nil {
				return fmt.Errorf("staged Archive item is incomplete, id=%d", item.ID)
			}
			if bytes.Equal(item.Data.Signature, result.Signature) {
				continue
			}
			data := proto.Clone(item.Data).(*entity.ArchiveManifestFile)
			data.Signature, data.Mode, data.MtimeNs = result.Signature, result.Mode, result.ModTimeNs
			if err := tx.Model(&Item{}).Where("id = ?", item.ID).Updates(map[string]any{"data": data, "size": result.SizeBytes}).Error; err != nil {
				return fmt.Errorf("record archived content failed, id=%d, %w", item.ID, err)
			}
		}
	}
}

// copyArchiveItems copies the pending manifest to the session and returns the items it left out
// because their known content needed no copy on this Media, the first failure of a file of its
// own, and the error that stopped the stream.
func (a *jobArchiveRunner) copyArchiveItems(ctx context.Context, session mediapkg.WriteSession) (skipped []skippedItem, fileErr, streamErr error) {
	// One attempt reads its pipeline tunables from the Library settings that own them.
	settings, err := executor.JobExecutionSettings(ctx)
	if err != nil {
		return nil, nil, err
	}

	// The results callback only hands outcomes to the writer; the shared writer stages each batch
	// of them outside the feed, so the copy pipeline never waits for a database write.
	reporter, err := newReporter(context.WithoutCancel(ctx), a)
	if err != nil {
		return nil, nil, err
	}
	// The writer is drained on every return path; Close is idempotent, so the run path below reads
	// its terminal error again.
	defer func() { _ = reporter.Close() }()
	// The Job's frozen choice decides whether reading an original also writes its signature cache;
	// an unset choice keeps writing it.
	var config Config
	if err := a.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return nil, nil, fmt.Errorf("read Archive config failed, %w", err)
	}
	hashPolicy := transfer.HashRead
	if choice := config.Spec.WriteSignatureCache; choice == nil || *choice {
		hashPolicy = transfer.HashReadRefresh
	}

	source := &copySource{runner: a, session: session, pageSize: int(settings.GetReadBatch()),
		target: config.Spec.GetTargetMediaCount(), written: make(map[string]bool), failures: &reporter.failures, report: reporter.onResults}
	if media := session.Media(); media != nil {
		source.mediaID = media.ID
	}
	source.reservations = session.Reservations()
	session.ReservePaths(a.manifestPath(ctx))
	buffers := executor.SessionBuffers(settings, session.Capabilities())
	options := append(mediapkg.WriteOptions(session),
		transfer.WithHashPolicy(hashPolicy),
		transfer.WithLogger(a.logger),
		transfer.WithEventHandler(a.archiveEventHandler(ctx)),
	)
	engine, err := transfer.NewStream(ctx, reporter.onResults, append(options, a.exe.TransferOptions(settings, buffers)...)...)
	if err != nil {
		return nil, nil, err
	}
	copyErr := source.consume(ctx, engine)

	// A failed staging write is the writer's terminal error, which stops the stream like the feed's
	// own stop. A file's own failure does not stop the feed and is reported apart from them.
	if err := reporter.Close(); err != nil && !errors.Is(copyErr, err) {
		if copyErr == nil {
			copyErr = err
		} else {
			copyErr = multierror.Append(copyErr, err).ErrorOrNil()
		}
	}
	fileErr = reporter.err()
	if fileErr != nil {
		fileErr = fmt.Errorf("Archive file failed, %w", fileErr)
	}
	if copyErr == nil {
		return source.skipped, fileErr, nil
	}
	return source.skipped, fileErr, fmt.Errorf("stream Archive copy failed, %w", copyErr)
}

// stagedMediaFiles yields the staged files for publication. A nonzero checked time records the
// read-back that confirmed them as their check.
func (a *jobArchiveRunner) stagedMediaFiles(ctx context.Context, checked time.Time, yield func(*library.MediaFile) error) error {
	// This source is consumed only after Media Finalize has admitted the staged results for publication.
	var cursor string
	for {
		// Keep the verified transfer manifest bounded while preserving actual Media path order.
		var items []*Item
		if err := a.db.WithContext(ctx).Where("status = ? AND media_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, cursor).
			Order("media_path").Limit(batchSize).Find(&items).Error; err != nil {
			return fmt.Errorf("query staged Archive items failed, cursor=%q, %w", cursor, err)
		}
		if len(items) == 0 {
			return nil
		}

		// Transferred bytes were verified, but this is not an independent read-back integrity check.
		for _, item := range items {
			if item.MediaPath == "" || item.Result == nil {
				return fmt.Errorf("staged Archive item is incomplete, id=%d", item.ID)
			}
			hash, err := entity.SignatureSHA256(item.Result.Signature)
			if err != nil {
				return fmt.Errorf("staged Archive item has an invalid signature, id=%d, %w", item.ID, err)
			}
			file := &library.MediaFile{
				Path: item.MediaPath, Size: item.Result.SizeBytes, StoredSize: item.Result.StoredSizeBytes,
				Mode: fs.FileMode(item.Result.Mode), ModTime: time.Unix(0, item.Result.ModTimeNs),
				WriteTime: time.Unix(0, item.Result.WriteTimeNs), Hash: hash,
				Expected: item.expected(),
			}
			if item.Result.Storage != nil {
				file.StorageMetadata = item.Result.Storage
			}
			if !checked.IsZero() {
				file.CheckedAtNS, file.HealthJobID = checked.UnixNano(), a.job.ID
			}
			if err := yield(file); err != nil {
				return err
			}
			cursor = item.MediaPath
		}
	}
}

func (a *jobArchiveRunner) resetStagedItems(ctx context.Context) error {
	if err := a.db.WithContext(ctx).Model(&Item{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_STAGED).
		Updates(map[string]any{
			"status": entity.CopyStatus_COPY_STATUS_PENDING, "media_path": "", "media_id": nil, "result": nil,
		}).Error; err != nil {
		return fmt.Errorf("reset staged Archive items failed, %w", err)
	}
	return nil
}

func (a *jobArchiveRunner) archiveEventHandler(ctx context.Context) transfer.EventHandler {
	return func(event transfer.Event) {
		switch value := event.(type) {
		case *transfer.EventUpdateCount:
			if value.Finished {
				a.logger.WithContext(ctx).Infof("archive copy indexed, files=%d bytes=%d", value.Files, value.Bytes)
			}
		case *transfer.EventUpdateProgress:
			a.progress.Get().UpdateSessionCurrent(value.Bytes, value.Files)
			// The event that advances the work counters also samples the copy stage, so the estimate
			// is produced by work rather than by a client polling.
			a.progress.Sample(a.Phase(), a.stageKey)
		}
	}
}

// manifestPath reports whether a file of the Archive ahead of relative is itself named path, so a
// numbered or suffixed name never takes the target path of a file already written.
func (a *jobArchiveRunner) manifestPath(ctx context.Context) func(string, string) (bool, error) {
	return func(path, relative string) (bool, error) {
		var count int64
		if err := a.db.WithContext(ctx).Model(&Item{}).Where("target_path = ? AND target_path < ?", path, relative).Count(&count).Error; err != nil {
			return false, fmt.Errorf("query Archive target path failed, path=%q, %w", path, err)
		}
		return count > 0, nil
	}
}

// unreportedNoSpace is the no-space marker for err, or nil when err already carries and prints it, so
// the Job error states the reason once.
func unreportedNoSpace(err error) error {
	marker := targetNoSpaceError(err)
	if marker != nil && errors.Is(err, marker) && strings.Contains(err.Error(), marker.Error()) {
		return nil
	}
	return marker
}
