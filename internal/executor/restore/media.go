package restore

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func (a *jobRestoreRunner) restoreMedia(ctx context.Context, target *entity.ReadMediaTarget) (returnErr error) {
	// Every Media operation ends in one record, whatever its outcome, built from what the attempt
	// established; an attempt with nothing pending starts no operation and records nothing.
	record := executor.MediaRecord{Operation: "restore", Kind: target.GetKind(), Device: target.GetDevice()}
	_, before := a.progressTotals()
	operation := false
	defer func() {
		// A panic is the operation's error; record it, then let it continue.
		recovered := recover()
		if recovered != nil {
			returnErr = fmt.Errorf("panic: %v", recovered)
		}
		if operation {
			_, after := a.progressTotals()
			record.Files, record.Bytes = after.Files-before.Files, after.Bytes-before.Bytes
			record.Err = returnErr
			a.exe.RecordMedia(context.WithoutCancel(ctx), a.job.ID, a.logger, record)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	// The summary is counted before this attempt's first checkpoint; its checkpoints advance it.
	if err := a.recountSummary(ctx); err != nil {
		operation = true
		return err
	}
	// Preserve the frozen FileVersion and destination identity through the complete transfer attempt.
	var pending int64
	if err := a.db.WithContext(ctx).Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error; err != nil {
		operation = true
		return err
	}
	if pending == 0 {
		return nil
	}
	operation = true

	// Prepare and validate the selected physical Media before entering the attempt.
	if _, err := a.exe.RestoreOutputPath(ctx, a.destination, ""); err != nil {
		return err
	}
	target, identified, err := a.frozenReadTarget(ctx, target)
	if identified != nil {
		record.Identity = identified.Identity
	}
	if err != nil {
		return err
	}
	record.Identity, record.MediaID = target.ExpectedIdentity, target.ExpectedMediaId
	// Identify the Media from the Library once: a candidate is usable only while its record still
	// has the frozen identity and profile, and the Tape scripts receive the record's current name.
	stored, err := a.exe.Lib().GetMedia(ctx, target.ExpectedMediaId)
	if err != nil {
		// A Media that is gone is not recorded by its ID.
		record.MediaID = 0
		return err
	}
	record.Identity, record.Name, record.MediaID = stored.Identity, stored.Name, stored.ID
	if stored.Identity != target.ExpectedIdentity || !proto.Equal(stored.Profile, target.ExpectedProfile) {
		return fmt.Errorf("Media read identity differs from the frozen expectation, media_id=%d identity=%q", stored.ID, stored.Identity)
	}
	// Finalizing the Media publishes everything staged from it, whether or not the read comes to it, so
	// what earlier attempts staged is checked before anything is read.
	if err := a.checkStaged(ctx, stored.ID); err != nil {
		return err
	}
	session, err := a.exe.OpenReadSession(ctx, a.job.ID, a.logger, a.state.MediaWait, target, stored.Name, identified)
	if err != nil {
		return err
	}
	// Every return after acquisition releases physical resources, after any result writer drains.
	finalized := false
	defer func() {
		if !finalized {
			_, err := session.Finalize(context.WithoutCancel(ctx), returnErr)
			returnErr = errors.Join(returnErr, err)
		}
	}()
	if err := a.db.WithContext(ctx).Model(&Copy{}).
		Where("media_id = ? AND status = ?", stored.ID, entity.CopyStatus_COPY_STATUS_PENDING).Count(&pending).Error; err != nil {
		return err
	}
	if pending == 0 {
		return fmt.Errorf("Restore Media has no pending items")
	}
	if err := a.db.WithContext(ctx).Model(&Copy{}).Where("media_id = ? AND health_pending = ?", stored.ID, true).
		Updates(map[string]any{"health_pending": false, "health_detail": nil}).Error; err != nil {
		return err
	}

	// Keep progress scoped to this complete Media attempt.
	progress := a.progress.Get()
	defer func() {
		if returnErr != nil {
			a.progress.Drop()
		}
	}()
	if err := a.state.Transition(executor.MediaOperationCopying); err != nil {
		return err
	}
	progress.StartSession()
	// The attempt identity is fixed here and shared by the sampling work path and the request path.
	a.lock.Lock()
	a.stageKey = progress.StagePrefix()
	a.lock.Unlock()
	// Native identity of restored outputs resolves each filesystem once per attempt.
	a.tracker = executor.NewTracker()

	// Run the shared transfer stream with capabilities owned by the read Session. The runner
	// owns the items, the callback only hands finished ones to the writer, and the shared writer
	// completes and stages each batch outside the feed.
	settings, err := executor.JobExecutionSettings(ctx)
	if err != nil {
		return err
	}
	buffer, err := newCopyBuffer(ctx, a)
	if err != nil {
		return err
	}
	// The writer is drained on every return path; Close is idempotent, so the run path below reads
	// its terminal error again.
	defer func() { _ = buffer.Close() }()
	source := &copyItems{runner: a, mediaID: stored.ID, session: session, batch: int(settings.GetReadBatch()), failures: &buffer.failures}

	// The Job's frozen choices decide which side of the copy also receives the signature cache.
	var config Config
	if err := a.db.WithContext(ctx).First(&config, 1).Error; err != nil {
		return fmt.Errorf("read Restore config failed, %w", err)
	}
	cacheSource, cacheTarget := signatureCacheSides(config.Spec, session.Capabilities().SignatureCache)
	options := []transfer.Option{
		transfer.WithHashPolicy(transfer.HashReadRefresh),
		// The engine replaces only the empty output this Job created exclusively before submitting the item.
		transfer.Overwrite(true),
		transfer.SetFromDevice(append(mediapkg.DeviceOptions(session.Capabilities().Read), transfer.RefreshSignatureCache(cacheSource))...),
		transfer.SetToDevice(transfer.RefreshSignatureCache(cacheTarget)),
		transfer.WithLogger(a.logger),
		transfer.WithEventHandler(a.restoreEventHandler(ctx)),
	}
	engine, err := transfer.NewStream(ctx, buffer.onResults, append(options, a.exe.TransferOptions(settings, executor.SessionBuffers(settings, session.Capabilities()))...)...)
	if err != nil {
		return err
	}
	a.logger.WithContext(ctx).Infof("restore copy started, media_id=%d", stored.ID)
	runErr := source.consume(ctx, engine)

	// Drain accepted results before combining transfer and checkpoint failures.
	// An earlier item failure must not hide a later persistence error.
	writeErr := buffer.Close()
	copyErr := errors.Join(runErr, writeErr)
	if err := a.state.Transition(executor.MediaOperationFinalizingMedia); err != nil {
		copyErr = errors.Join(copyErr, err)
	}

	// Finalize physical resources before committing the successful progress checkpoint.
	finalized = true
	_, finalizeErr := session.Finalize(context.WithoutCancel(ctx), copyErr)
	if finalizeErr != nil {
		return errors.Join(copyErr, finalizeErr)
	}
	healthErr := a.publishHealth(context.WithoutCancel(ctx), stored.ID)
	publicationErr := a.finalizeOutputs(context.WithoutCancel(ctx), stored.ID)
	if copyErr != nil || healthErr != nil || publicationErr != nil {
		return errors.Join(copyErr, healthErr, publicationErr)
	}
	progress.CommitSession()
	return nil
}

// frozenReadTarget also returns what identifying the medium reported, which the read Session uses.
// It returns the identification with the error when the medium identifies but matches no pending Media.
func (a *jobRestoreRunner) frozenReadTarget(ctx context.Context, target *entity.ReadMediaTarget) (*entity.ReadMediaTarget, *devicepkg.Identification, error) {
	// Resolve only the physical selector; the loaded medium's identity selects the pending Media.
	selected := &entity.ReadMediaTarget{Kind: target.Kind, Device: target.Device, ScriptGroup: target.ScriptGroup}
	identified, err := a.exe.IdentifyDevice(ctx, a.job.ID, target.Kind, target.Device, a.state.MediaWait, a.logger)
	if err != nil {
		return nil, nil, err
	}
	frozen, err := a.frozenMedia(ctx, target.Kind, identified.Identity)
	if err != nil {
		return nil, identified, err
	}

	// Rebuild trusted expectations instead of allowing the caller to substitute a cartridge profile.
	selected.ExpectedMediaId, selected.ExpectedIdentity = frozen.ID, frozen.Identity
	selected.ExpectedProfile = proto.Clone(frozen.Profile).(*entity.MediaProfile)
	return selected, identified, nil
}

// pendingMedia selects the frozen Media that still have a pending candidate.
func (a *jobRestoreRunner) pendingMedia(ctx context.Context) *gorm.DB {
	pending := a.db.Model(&Copy{}).Select("1").
		Where("copies.media_id = media.id AND copies.status = ?", entity.CopyStatus_COPY_STATUS_PENDING)
	return a.db.WithContext(ctx).Model(&Media{}).Where("EXISTS (?)", pending)
}

// frozenMedia resolves a loaded medium's identity only against this Job's pending Media facts of its
// kind, by the rule every identification shares.
func (a *jobRestoreRunner) frozenMedia(ctx context.Context, kind entity.MediaKind, identity string) (*Media, error) {
	// Inspect matching frozen rows one at a time; the identity alone must select one Media.
	rows, err := a.pendingMedia(ctx).Where("identity = ?", identity).Order("id").Rows()
	if err != nil {
		return nil, fmt.Errorf("read frozen Restore Media failed, %w", err)
	}
	defer rows.Close()
	var selected *Media
	for rows.Next() {
		var media Media
		if err := a.db.ScanRows(rows, &media); err != nil {
			return nil, fmt.Errorf("decode frozen Restore Media failed, %w", err)
		}
		if media.Profile.MediaKind() != kind {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf("Media %q has ambiguous frozen pending Restore candidates", identity)
		}
		selected = &media
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read frozen Restore Media failed, %w", err)
	}
	if selected == nil {
		return nil, fmt.Errorf("Media %q has no frozen pending Restore candidate", identity)
	}
	return selected, nil
}

func (a *jobRestoreRunner) publishHealth(ctx context.Context, mediaID int64) error {
	// A finalized read session makes its bounded per-copy observations eligible for inventory publication.
	var after int64
	for {
		var copies []Copy
		if err := a.db.WithContext(ctx).Where("media_id = ? AND id > ? AND health_pending = ?", mediaID, after, true).
			Order("id").Limit(batchSize).Find(&copies).Error; err != nil {
			return err
		}
		if len(copies) == 0 {
			return nil
		}
		var observations []*library.PositionHealthObservation
		ids := make([]int64, len(copies))
		for index, copy := range copies {
			ids[index], after = copy.ID, copy.ID
			if positionID := copy.PlacementDetail.GetPositionId(); positionID != 0 {
				observations = append(observations, &library.PositionHealthObservation{
					PositionID: positionID, Health: copy.HealthDetail.GetStatus(),
					CheckedAtNS: copy.HealthDetail.GetCheckedAtNs(), JobID: a.job.ID,
				})
			}
		}
		if err := a.exe.Lib().PublishPositionHealth(ctx, observations...); err != nil {
			return err
		}
		if err := a.db.WithContext(ctx).Model(&Copy{}).Where("id IN ?", ids).Update("health_pending", false).Error; err != nil {
			return err
		}
	}
}

// signatureCacheSides reads the Job's two frozen choices: whether the copy writes the signature
// cache onto the Media files it reads and onto the restored files. An unset choice writes. Only
// Media with a signature cache, Volumes, receive one, so a Restore never changes a Tape or a Disc.
func signatureCacheSides(spec *entity.RestoreJobSpec, mediaCache bool) (source, target bool) {
	write := func(choice *bool) bool { return choice == nil || *choice }
	return mediaCache && write(spec.WriteSourceSignatureCache), write(spec.WriteTargetSignatureCache)
}
