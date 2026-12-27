package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

// copySource pages the PENDING manifest and hands each page to the engine as caller-owned items.
// It stops handing over items once a copy target reports its capacity boundary, unless compressed
// copies still hold reservations that may make the refused file fit.
type copySource struct {
	runner   *jobArchiveRunner
	session  mediapkg.WriteSession
	pageSize int

	cursor    string
	page      []*Item
	originals *executor.OriginalResolver
	index     int
	prepared  []*copyItem
	readModes map[int64]bool

	// stopped is set once the Media refused the next file, so no later item is handed over.
	stopped bool
	// settling is set when the Media refused a file while compressed copies still held their
	// reservations: the admitted prefix is handed over, and the next page first waits for those
	// copies to settle, then offers the refused file again.
	settling bool
	// reservations is the Media's compressed-copy reservations.
	reservations *mediapkg.Reservations
	// hardStopped closes when the engine stops hard; a wait for reservations ends with it, since the engine drops
	// the copies it had not started and their reservations never settle.
	hardStopped <-chan struct{}
	// failures orders the files handed to the engine for the reporter's I/O failure limit.
	failures *mediapkg.ReadFailures
	// unread is the file that the engine never gets: its original failed to resolve, or the Media refused it,
	// and reading it would serve nothing. It takes its place in read order once the files before it are
	// handed to the engine, and report records it like a result of the engine.
	unread *transfer.Result
	report func([]transfer.Result) error

	// target is the Job's target Media count, or zero without one. mediaID is the chosen Media's
	// registered ID, zero for a new Media; content holds the current page's Catalog Media per
	// known signature and written the known content this attempt handed to the Media.
	target  uint32
	mediaID int64
	content map[string][]int64
	written map[string]bool
	// skipped lists the items left out of this attempt; publication settles them.
	skipped []skippedItem
}

// skippedItem is a manifest row this attempt did not copy because its known content needed no copy.
type skippedItem struct {
	id        int64
	signature []byte
}

// nextPage returns the next bounded page of prepared items, or io.EOF once the manifest is
// exhausted or the Media reported its capacity boundary.
func (s *copySource) nextPage(ctx context.Context) ([]transfer.Item, error) {
	for {
		if unread := s.unread; unread != nil {
			s.unread = nil
			s.failures.Issue([]transfer.Item{unread.Job})
			if err := s.report([]transfer.Result{*unread}); err != nil {
				return nil, err
			}
		}
		if s.stopped {
			return nil, io.EOF
		}
		if s.settling {
			if err := s.reservations.Wait(ctx, s.hardStopped); err != nil {
				return nil, err
			}
			s.settling = false
		}
		for s.index == len(s.page) {
			if err := s.loadPage(ctx); err != nil {
				return nil, err
			}
		}

		batch, err := s.prepareItems(ctx)
		if err != nil {
			return nil, err
		}
		// Nothing was admitted before the refusal or the failed original: settle it here instead of
		// submitting an empty page. The copies that hold reservations were all handed over earlier.
		if len(batch) == 0 && (s.settling || s.unread != nil) {
			continue
		}
		items := make([]transfer.Item, 0, len(batch))
		for _, item := range batch {
			items = append(items, item)
		}
		return items, nil
	}
}

func (s *copySource) consume(ctx context.Context, engine *transfer.StreamCopyer) error {
	s.hardStopped = engine.HardStopped()
	return mediapkg.RunCopyPages(ctx, engine, s.failures, s.nextPage)
}

// loadPage reads the next short manifest page after the previous page is fully translated.
func (s *copySource) loadPage(ctx context.Context) error {
	var page []*Item
	if err := s.runner.db.WithContext(ctx).
		Where("status = ? AND target_path > ?", entity.CopyStatus_COPY_STATUS_PENDING, s.cursor).
		Order("target_path").Limit(s.pageSize).Find(&page).Error; err != nil {
		return fmt.Errorf("query archive copy page failed, cursor=%q, %w", s.cursor, err)
	}
	if len(page) == 0 {
		return io.EOF
	}

	// Resolve the page's selected originals together instead of once per copied file.
	ids := make([]int64, 0, len(page))
	for _, item := range page {
		if item.Data.LibrarySelected && item.Data.FileId != 0 {
			ids = append(ids, item.Data.FileId)
		}
	}
	s.page, s.index, s.originals = page, 0, nil

	// A target Media count reads the page's known content coverage once.
	if s.target > 0 {
		signatures := make([][]byte, 0, len(page))
		for _, item := range page {
			if signature := item.Data.GetSignature(); len(signature) > 0 {
				signatures = append(signatures, signature)
			}
		}
		content, err := s.runner.exe.Lib().ContentMedia(ctx, signatures)
		if err != nil {
			return err
		}
		s.content = content
	}
	if len(ids) == 0 {
		return nil
	}
	originals, err := s.runner.exe.NewOriginalResolver(ctx, ids)
	if err != nil {
		return err
	}
	s.originals = originals
	return nil
}

// prepareItems resolves the source path and the Media target of the next bounded prefix.
// An original that fails to resolve ends the batch before it, and a target that reports its capacity
// boundary ends the batch before the file that does not fit.
func (s *copySource) prepareItems(ctx context.Context) ([]*copyItem, error) {
	// Keep resolution state bounded to the current manifest page.
	if s.prepared == nil {
		s.prepared = make([]*copyItem, 0, s.pageSize)
		if s.readModes == nil {
			s.readModes = make(map[int64]bool)
		}
	}
	// Admit the pending prefix until Media refuses a target.
	for s.index < len(s.page) {
		item := &copyItem{runner: s.runner, item: s.page[s.index]}
		s.index++
		s.cursor = item.item.TargetPath
		if s.skips(item.item) {
			continue
		}

		// Translate one manifest row without retaining it after the bounded page advances.
		err := s.resolveSource(ctx, item)
		var failure *executor.OriginalError
		if errors.As(err, &failure) {
			// Only this file fails; it stays PENDING and the files behind it follow.
			s.unread = &transfer.Result{Job: item, Err: err}
			break
		}
		if err != nil {
			return nil, err
		}
		target, err := s.mediaTarget(ctx, item.item)
		if err == nil {
			err = target.Validate()
		}
		if err == nil && !target.Listed && target.Identifier(item.item.TargetPath) == "" {
			err = fmt.Errorf("Media target has no path to report the copy under")
		}
		if errors.Is(err, mediapkg.ErrCapacityBoundary) && s.reservations.Open() {
			// The copies still open may return enough capacity for this file: hand over what was
			// admitted, and offer the file again once they settle.
			s.index--
			s.settling = true
			break
		}
		if err != nil {
			// The refused file still receives one terminal outcome, and it and the remaining
			// PENDING suffix stay PENDING for the next Media attempt.
			s.stopped = true
			if errors.Is(err, mediapkg.ErrCapacityBoundary) {
				item.preparedErr = fmt.Errorf(
					"archive file does not fit on Media, path=%q size=%d, %w",
					item.item.TargetPath, item.item.Size, mediapkg.ErrTargetNoSpace,
				)
			} else {
				item.preparedErr = fmt.Errorf(
					"resolve archive Media target failed, path=%q, %w", item.item.TargetPath, err,
				)
			}
			s.unread = &transfer.Result{Job: item}
			break
		}
		item.mediaTarget = target
		s.prepared = append(s.prepared, item)
		if signature := item.item.Data.GetSignature(); s.target > 0 && len(signature) > 0 {
			s.written[string(signature)] = true
		}
	}

	batch := s.prepared
	s.prepared = nil
	return batch, nil
}

// mediaTarget opens an item's Media target; the session resolves a taken name, a compressed copy's
// suffixed one included, with the naming function.
func (s *copySource) mediaTarget(_ context.Context, item *Item) (mediapkg.TargetRef, error) {
	return s.session.Target(item.TargetPath, item.Size)
}

// skips leaves out an item whose known content this Media already holds, through the Catalog or a
// copy this attempt handed over, or whose content already reaches the target Media count.
func (s *copySource) skips(item *Item) bool {
	signature := item.Data.GetSignature()
	if s.target == 0 || len(signature) == 0 {
		return false
	}
	media := s.content[string(signature)]
	if !s.written[string(signature)] && !slices.Contains(media, s.mediaID) && len(media) < int(s.target) {
		return false
	}
	s.skipped = append(s.skipped, skippedItem{id: item.ID, signature: signature})
	return true
}

// resolveSource chooses the physical source path once before the item enters the engine. An
// executor.OriginalError is the file's own failure.
func (s *copySource) resolveSource(ctx context.Context, copy *copyItem) error {
	item := copy.item
	if item.Data.FileId == 0 {
		if err := s.runner.captureRawInput(ctx, item); err != nil {
			return err
		}
		if err := s.runner.db.WithContext(ctx).Model(item).Updates(map[string]any{
			"data": item.Data,
			"size": item.Size,
		}).Error; err != nil {
			return err
		}
	}
	if !item.Data.LibrarySelected {
		return nil
	}

	// Resolve the selected File's current original without re-admitting live roots.
	filename, locationID, err := s.originals.Resolve(ctx, item.expected())
	if err != nil {
		return err
	}
	useMmap, ok := s.readModes[locationID]
	if !ok {
		location, err := s.runner.exe.Lib().GetLocation(ctx, locationID)
		if err != nil {
			return err
		}
		useMmap = location.Config.GetUseMmap()
		s.readModes[locationID] = useMmap
	}
	copy.useMmap = useMmap
	if filename == item.Data.SourcePath {
		return nil
	}

	// Record a relocated original before its bytes enter the engine.
	item.Data.SourcePath = filename
	if err := s.runner.db.WithContext(ctx).Model(&Item{}).
		Where("id = ? AND status = ?", item.ID, entity.CopyStatus_COPY_STATUS_PENDING).
		Update("data", item.Data).Error; err != nil {
		return err
	}
	return nil
}

// copyItem is the caller-owned transfer item. It keeps its own manifest row, the resolved target
// path, and the outcome preparation could not resolve, so the results callback recovers all of
// it from Result.Job alone.
type copyItem struct {
	runner  *jobArchiveRunner
	item    *Item
	useMmap bool

	// mediaTarget is the target the engine is asked to write; preparedErr is why the Media refused the file,
	// which then never reaches the engine.
	mediaTarget mediapkg.TargetRef
	preparedErr error
}

var _ transfer.Item = (*copyItem)(nil)

func (c *copyItem) Source() string {
	return c.item.Data.GetSourcePath()
}

func (c *copyItem) ReadMode() transfer.ReadMode {
	if c.useMmap {
		return transfer.ReadMapped
	}
	return transfer.ReadBuffered
}

func (c *copyItem) Targets() []string {
	if c.mediaTarget.Listed {
		return nil
	}
	return []string{c.mediaTarget.Identifier(c.item.TargetPath)}
}

// TargetEncoder compresses a native target the Media stores as a compressed copy.
func (c *copyItem) TargetEncoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return c.mediaTarget.Encoder()
}

// ContentTargets aligns the selected endpoint with its frozen display identifier.
func (c *copyItem) ContentTargets() []transfer.ContentTarget {
	if c.mediaTarget.Listed {
		return nil
	}
	return []transfer.ContentTarget{c.mediaTarget.Content}
}

// itemOutcome is one copy result waiting for the writer.
type itemOutcome struct {
	id         int64
	source     string
	mediaPath  string
	copyResult *entity.ArchiveCopyResult
}

// reporter is the result path of one copy attempt. The results callback validates what the engine
// reports, hands the outcomes a durable row can express to the writer, and returns; the shared
// writer stages each batch outside the feed. The first file without a durable result is kept as the
// attempt's error and the run continues, because its PENDING row is what a later attempt retries.
type reporter struct {
	runner *jobArchiveRunner
	writer *executor.ResultWriter[itemOutcome]
	// failures stops the copy once originals fail with I/O errors too many times in a row.
	failures mediapkg.ReadFailures

	mutex sync.Mutex
	// fileErr is the first failure of a file for its own reason.
	fileErr error
	// noSpaceErr is the first no-space outcome, which Finalize and the capacity checkpoint need too. The file
	// that does not fit is known before the files ahead of it are read, so it hides none of their failures.
	noSpaceErr error
}

func newReporter(ctx context.Context, runner *jobArchiveRunner) (*reporter, error) {
	value := &reporter{runner: runner}
	writer, err := executor.NewResultWriter(ctx, value.writeBatch)
	if err != nil {
		return nil, err
	}
	value.writer = writer
	return value, nil
}

// onResults validates one batch of results and hands the outcomes it can persist to the writer. A
// result that carries an error arrives on its own and is classified as it arrives; successes arrive
// in batches and keep the batch they arrived in. A staging failure is reported to the engine, which stops
// the feed exactly like a caller cancellation.
func (r *reporter) onResults(results []transfer.Result) error {
	batch := make([]itemOutcome, 0, len(results))
	var stop error
	for _, result := range results {
		item, ok := result.Job.(*copyItem)
		if !ok {
			r.recordError(fmt.Errorf("archive copy result carries an unknown item"))
			continue
		}
		// A compressed copy that ended before its encoder closed returns its reservation here.
		item.mediaTarget.Encoding.Abandon()
		// A failed original only fails its file, unless its device is lost or too many fail in a row; a
		// failed Media write ends writing to that Media. Either stop keeps this item's own outcome.
		readErr, writeErr := mediapkg.SplitCopyFailure(result)
		if err := r.failures.Observe(result.Job, readErr); err != nil && stop == nil {
			stop = err
		}
		if stop == nil && mediapkg.IsReadUnavailable(readErr) {
			stop = usertext.With(fmt.Errorf("archive stopped, a device is unavailable, %w", readErr), "YATM stopped the write because a disk or device is not available. Connect it, and start the write again.")
		}
		if writeErr != nil && stop == nil && stopsMediaWrite(writeErr) {
			stop = fmt.Errorf("archive Media write failed, path=%q, %w", item.item.TargetPath, writeErr)
		}
		if result.Err != nil {
			// An item the engine could not process keeps its PENDING row, because it produced no durable
			// result this attempt. Its target can have failed beside its original, which ends the Media for
			// every file behind it too; a full Media is a reason of its own.
			cause := result.Err
			for _, target := range result.Targets {
				switch {
				case target.Err == nil, errors.Is(target.Err, cause):
				case mediapkg.IsTargetNoSpace(target.Err):
					r.recordError(fmt.Errorf("archive file was not written, path=%q, %w", item.item.TargetPath, target.Err))
				default:
					cause = errors.Join(cause, target.Err)
				}
			}
			r.recordUnread(item.item, cause)
			item.runner.logUnwritten(item.item, cause)
			continue
		}
		outcome, err := item.runner.acceptCopyResult(item, result)
		if err != nil {
			r.recordError(err)
			item.runner.logUnwritten(item.item, err)
			continue
		}
		batch = append(batch, outcome)
	}
	if err := r.writer.Enqueue(batch...); err != nil {
		stop = err
	}
	return stop
}

// recordUnread keeps the failure of a file that has no target result, unless the copy ended before it read the
// file: that says nothing about the file, and the reason is reported where it arose.
func (r *reporter) recordUnread(item *Item, err error) {
	if errors.Is(err, transfer.ErrNotStarted) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return
	}
	r.recordError(usertext.With(fmt.Errorf("archive original was not read, path=%q, %w", item.TargetPath, err), "YATM cannot read the original of %q. Make sure that the file exists and that its disk is mounted.", item.TargetPath))
}

// stopsMediaWrite reports a target failure that describes the Media rather than this file. A
// target refusing the file's own name or metadata, or a member the endpoint settled, fails only that
// file; no space already ends writing through the capacity rule.
func stopsMediaWrite(err error) bool {
	switch {
	case errors.Is(err, transfer.ErrMemberSettled), errors.Is(err, transfer.ErrTargetMetadata),
		mediapkg.IsTargetNoSpace(err), mediapkg.IsTargetNameRefused(err):
		return false
	}
	return true
}

// writeBatch stages one batch of outcomes; a failure is the writer's terminal error, which stops
// the run and reaches the attempt through Close.
func (r *reporter) writeBatch(ctx context.Context, batch []itemOutcome) error {
	return r.runner.flushOutcomes(ctx, batch)
}

// Close drains the staged outcomes, waits for every write, and returns the terminal error.
func (r *reporter) Close() error {
	return r.writer.Close()
}

// err reports the first file of this attempt that failed on its own, or a result no durable row
// can express, and the first no-space outcome.
func (r *reporter) err() error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return errors.Join(r.fileErr, r.noSpaceErr)
}

// recordError keeps the first per-item error that no durable result can express, and the first
// no-space outcome apart from it.
func (r *reporter) recordError(err error) {
	if err == nil {
		return
	}
	r.mutex.Lock()
	defer r.mutex.Unlock()
	switch {
	case mediapkg.IsTargetNoSpace(err):
		if r.noSpaceErr == nil {
			r.noSpaceErr = err
		}
	case r.fileErr == nil:
		r.fileErr = err
	}
}

// flushOutcomes persists one batch of outcomes as one operation boundary, so a copy attempt
// performs a bounded number of database writes instead of one per item. An item with no
// durable result keeps its PENDING row and reports its own error through the runner.
func (a *jobArchiveRunner) flushOutcomes(ctx context.Context, batch []itemOutcome) error {
	rows := make([]*Item, 0, len(batch))
	for _, outcome := range batch {
		rows = append(rows, &Item{ID: outcome.id, Status: entity.CopyStatus_COPY_STATUS_STAGED, MediaPath: outcome.mediaPath, Result: outcome.copyResult})
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return resource.UpdateRows(tx, rows, "id", "status", "media_path", "result")
	}); err != nil {
		return fmt.Errorf("stage archive copy results failed, count=%d, %w", len(batch), err)
	}
	return nil
}

// acceptCopyResult records one successful transfer result.
// It returns the row to persist, or the error that leaves the item PENDING.
func (a *jobArchiveRunner) acceptCopyResult(c *copyItem, result transfer.Result) (itemOutcome, error) {
	// Reject unwritten targets while retaining their original diagnostic causes.
	item := c.item
	outcome := itemOutcome{id: item.ID, source: item.Data.GetSourcePath()}
	if c.preparedErr != nil {
		// The Media refused the file before the copy.
		return outcome, c.preparedErr
	}
	var target transfer.TargetResult
	if c.mediaTarget.Listed {
		// A listed copy is only read and hashed, so the engine reports no target.
		if len(result.Targets) != 0 || len(result.SHA256) == 0 {
			return outcome, fmt.Errorf("archive listed file has inconsistent result, source=%q", item.Data.SourcePath)
		}
	} else {
		if len(result.Targets) == 0 {
			return outcome, fmt.Errorf("archive file has no target result, source=%q", item.Data.SourcePath)
		}
		if len(result.Targets) != 1 {
			return outcome, fmt.Errorf("archive file has inconsistent target result, source=%q", item.Data.SourcePath)
		}
		target = result.Targets[0]
		if target.Err != nil {
			if errors.Is(target.Err, transfer.ErrTargetNoSpace) {
				return outcome, fmt.Errorf(
					"archive Media has no space for file, path=%q, %w",
					item.TargetPath, errors.Join(mediapkg.ErrTargetNoSpace, target.Err),
				)
			}
			return outcome, fmt.Errorf("archive file was not written, path=%q, %w", item.TargetPath, target.Err)
		}

		// Only complete copy facts can become a staged candidate for Media validation.
		if target.Path != c.mediaTarget.Identifier(item.TargetPath) {
			return outcome, fmt.Errorf("archive copy result path mismatch, target=%q", target.Path)
		}
	}
	if !result.Mode.IsRegular() {
		return outcome, fmt.Errorf("archive source is not an ordinary file, source=%q", item.Data.SourcePath)
	}
	mtime, err := entity.Nanoseconds(result.ModTime)
	if err != nil {
		return outcome, err
	}
	writtenAt, err := entity.Nanoseconds(result.WriteTime)
	if err != nil {
		return outcome, err
	}
	signature, err := entity.NewFileSignature(result.SHA256, result.Size)
	if err != nil {
		return outcome, err
	}
	// A tar member reports its placement and the bytes its frames occupy, and the engine the bytes of a
	// compressed native copy, which names its algorithm; nil means the copy occupies its size.
	position, stored := c.mediaTarget.Position()
	storage := position.GetMetadata()
	if encoding := c.mediaTarget.Encoding; encoding != nil {
		size := target.StoredSize
		storage, stored = entity.WithCompression(storage, string(encoding.Stream.Algorithm)), &size
		// The content signature is known, so the stored bytes' signature accompanies it.
		if len(target.StoredSHA256) != 0 {
			if storage.StoredSignature, err = entity.NewFileSignature(target.StoredSHA256, size); err != nil {
				return outcome, err
			}
		}
	}
	copyResult := &entity.ArchiveCopyResult{
		SizeBytes:       result.Size,
		Mode:            uint32(result.Mode),
		ModTimeNs:       mtime,
		WriteTimeNs:     writtenAt,
		Signature:       signature,
		Storage:         storage,
		StoredSizeBytes: stored,
	}
	if err := copyResult.Validate(); err != nil {
		return outcome, err
	}
	// A compressed native copy's Media path carries its suffix.
	outcome.mediaPath = c.mediaTarget.MediaPath
	outcome.copyResult = copyResult
	if c.mediaTarget.Copied != nil {
		c.mediaTarget.Copied(item.Data.GetSourcePath())
	}
	return outcome, nil
}

// logUnwritten reports one file this attempt did not write, classifying target failures through
// stable error identity for diagnostic logs.
func (a *jobArchiveRunner) logUnwritten(item *Item, err error) {
	if item == nil {
		return
	}
	source, size := item.Data.GetSourcePath(), item.Size
	switch {
	case mediapkg.IsTargetNoSpace(err):
		a.logger.WithField("reason", archiveMediaNoSpaceReason).Warnf(
			"archive file not written, source=%q size=%d", source, size,
		)
	case errors.Is(err, context.Canceled):
		// A graceful stop abandons the items it already accepted, which is not a finding.
		a.logger.Debugf("archive copy stopped before file, source=%q", source)
	default:
		a.logger.WithError(err).Warnf("archive file could not be processed, source=%q", source)
	}
}
