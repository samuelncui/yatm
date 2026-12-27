package restore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/protobuf/proto"
)

// loadCopyRows returns the next page of the Media's pending copies in the order of idx_copies_media_status_order:
// the placement order key, which a random-access Media's copies leave empty, then the path.
func (a *jobRestoreRunner) loadCopyRows(
	ctx context.Context,
	mediaID int64,
	cursorOrder []byte,
	cursorPath string,
	cursorID int64,
	limit int,
) ([]*Copy, error) {
	// An empty order read back as nil would bind as NULL and end the keyset paging.
	if cursorOrder == nil {
		cursorOrder = []byte{}
	}
	query := a.db.WithContext(ctx).
		Where("status = ? AND media_id = ? AND held = ?", entity.CopyStatus_COPY_STATUS_PENDING, mediaID, false)
	if cursorID != 0 {
		query = query.Where(
			"placement_order > ? OR "+
				"(placement_order = ? AND placement_path > ?) OR "+
				"(placement_order = ? AND placement_path = ? AND id > ?)",
			cursorOrder, cursorOrder, cursorPath, cursorOrder, cursorPath, cursorID,
		)
	}
	var copies []*Copy
	if err := query.Order("placement_order, placement_path, id").Limit(limit).Find(&copies).Error; err != nil {
		return nil, fmt.Errorf(
			"query Restore copy page failed, media_id=%d storage_order=%x media_path=%q id=%d, %w",
			mediaID,
			cursorOrder,
			cursorPath,
			cursorID,
			err,
		)
	}
	return copies, nil
}

// copyJob is one caller-owned Restore item: the frozen candidate it transfers and the paths the engine
// must use. It is pure data, so the results callback recovers the candidate by asserting
// Result.Job back to this type.
type copyJob struct {
	*media.BoundSource
	target string
	copy   *copyCandidate
	// rebuild makes the bytes of a step of a rebuild; nil for a copy.
	rebuild *rebuildSource
}

func (j *copyJob) Targets() []string { return []string{j.target} }

// copyItems feeds a fixed sequential execution order or ordinary random-access manifest pages.
// Every result is persisted independently by the results callback.
type copyItems struct {
	runner *jobRestoreRunner
	// mediaID is the loaded Media, or scratchMediaID without a session for the files that need none.
	mediaID int64
	session media.ReadSession
	batch   int
	// sources reads what rebuilds need, and results is the directory of their intermediate results.
	sources *sourceReader
	results string
	// outputs is the destination as it was checked for the current page.
	outputs *executor.RestoreOutputs

	cursorOrder []byte
	cursorPath  string
	cursorID    int64
	failure     error
	// stopped is why the feed ended before its last page: a lost device, the read failure limit, a
	// persistence failure or cancellation. A stopped read reads nothing more.
	stopped     error
	prepared    bool
	exhausted   bool
	sequence    *readplan.Sequence
	readStarted time.Time
	// failures orders the files handed to the engine for the buffer's I/O failure limit.
	failures *media.ReadFailures
	// unresolved is the copy whose source failed to resolve in the page being built. It takes its
	// place in read order once the items before it are handed to the engine.
	unresolved *resolution
	// carry holds the candidates of a page left unresolved behind that copy.
	carry []*copyCandidate
}

// resolution stands for one source resolution in the read order of the files handed to the engine.
type resolution struct {
	copy *copyCandidate
	err  error
}

func (r *resolution) Source() string    { return r.copy.MediaPath }
func (r *resolution) Targets() []string { return nil }

// nextPage returns the next bounded page of transferable candidates, or io.EOF once the
// manifest is exhausted.
func (s *copyItems) nextPage(ctx context.Context) ([]transfer.Item, error) {
	// Prepare the complete selected-Media order before the engine can move the source.
	if !s.prepared {
		if s.session.Capabilities().Read == media.AccessSequential {
			if err := s.prepareSequence(ctx); err != nil {
				return nil, err
			}
		}
		s.prepared = true
	}

	// A source that failed to resolve is settled before anything is resolved after it.
	for {
		if err := s.settleUnresolved(); err != nil {
			return nil, err
		}
		items, err := s.resolvePage(ctx)
		if err != nil {
			return nil, err
		}
		if len(items) > 0 {
			return items, nil
		}
		if s.unresolved == nil {
			return nil, io.EOF
		}
	}
}

// resolvePage resolves enough ranks to fill one handoff, up to the first copy whose source fails to
// resolve; local skips never discard later ranks.
func (s *copyItems) resolvePage(ctx context.Context) ([]transfer.Item, error) {
	items := make([]transfer.Item, 0, min(s.batch, batchSize))
	for len(items) < s.batch && s.unresolved == nil {
		page, err := s.takeCandidates(ctx, s.batch-len(items))
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		for i, copy := range page {
			s.advance(copy)
			item, err := s.resolve(ctx, copy)
			if err != nil {
				// Local failures leave this candidate pending while independent files continue.
				if err := s.recordFailure(ctx, copy, err); err != nil {
					return nil, err
				}
			} else if item != nil {
				items = append(items, item)
			}
			if len(items) == s.batch || s.unresolved != nil {
				s.carry = append(slices.Clone(page[i+1:]), s.carry...)
				break
			}
		}
	}
	return items, nil
}

// takeCandidates returns the candidates left behind an unresolved copy before any later page, whose outputs it
// looks up in the Library.
func (s *copyItems) takeCandidates(ctx context.Context, limit int) ([]*copyCandidate, error) {
	if len(s.carry) != 0 {
		n := min(limit, len(s.carry))
		page := s.carry[:n]
		s.carry = s.carry[n:]
		return page, nil
	}
	page, err := s.nextCandidates(ctx, limit)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, len(page))
	for _, candidate := range page {
		if candidate.TargetPath != "" {
			targets = append(targets, candidate.TargetPath)
		}
	}
	owned, err := s.runner.readOriginals(ctx, targets)
	if err != nil {
		return nil, err
	}
	for _, candidate := range page {
		candidate.originalAtTarget = owned[candidate.TargetPath]
	}
	return page, nil
}

// settleUnresolved gives the copy whose source failed its place in read order and applies the read
// rules to it.
func (s *copyItems) settleUnresolved() error {
	failure := s.unresolved
	if failure == nil {
		return nil
	}
	s.unresolved = nil
	return s.observeResolution(failure)
}

// observeResolution records one source resolution as a read outcome and returns the stop it
// shows: the read failure limit or a lost device. A failure of any other kind stays the copy's own.
func (s *copyItems) observeResolution(item *resolution) error {
	s.failures.Issue([]transfer.Item{item})
	stop := s.failures.Observe(item, item.err)
	if stop == nil && media.IsReadUnavailable(item.err) {
		stop = fmt.Errorf("restore stopped, a device is unavailable, %w", item.err)
	}
	return stop
}

func (s *copyItems) consume(ctx context.Context, engine *transfer.StreamCopyer) (rerr error) {
	// Always release a partially consumed order after the engine has drained accepted work; a complete
	// planned read logs its realized time beside the estimates.
	defer func() {
		rerr = executor.CloseReadOrder(ctx, s.runner.logger, "Restore", s.sequence, s.readStarted, rerr)
	}()
	s.stopped = media.RunCopyPages(ctx, engine, s.failures, s.nextPage)
	return errors.Join(s.stopped, s.failure)
}

func (s *copyItems) prepareSequence(ctx context.Context) error {
	// Optional estimates choose a complete route before any source is entered.
	provider, reason, err := s.session.ReadOrder(ctx)
	if err != nil {
		return err
	}

	// Copies without recorded extents read in the order of the starts the mounted Media reports,
	// which leaves the planner nothing to price.
	unordered, err := s.runner.hasUnorderedCopies(ctx, s.mediaID)
	if err != nil {
		return err
	}
	if unordered {
		return s.sortByStart(ctx)
	}

	// Ordinary LOGICAL reads already have an indexed manifest order and need no disposable copy.
	if provider == nil {
		s.runner.logger.WithContext(ctx).WithField("read_order", reason).
			WithField("planning_ns", int64(0)).Info("Restore read order prepared")
		return nil
	}

	// The attempt holds its disposable index under the shared Work temporary root.
	sequence, err := executor.PlanReadOrder(
		ctx, s.runner.logger, "Restore", s.runner.exe.Paths().Work, s.session, provider, s.readSpans(ctx, provider),
	)
	s.sequence, s.readStarted = sequence, time.Now()
	return err
}

// sortByStart reads this Media's pending copies in the order of their first blocks: the recorded
// order key, or for a copy whose record has no extents the start the mounted Media reports. A copy
// without a reported start fails alone, as a failed read does, unless the read is unavailable. The
// lookups run in manifest path order ahead of any read: a failed one counts toward the read failure
// limit and a successful one resets its run.
func (s *copyItems) sortByStart(ctx context.Context) error {
	const reason = "LOGICAL: copies without recorded extents follow the start the mounted Media reports"
	started := time.Now()
	keys := func(yield func(readplan.Keyed, error) bool) {
		for copy, err := range s.pendingCopies(ctx) {
			if err != nil {
				yield(readplan.Keyed{}, err)
				return
			}
			key := copy.StorageOrder
			if len(key) == 0 {
				key, err = s.session.OrderKey(media.ReadRequest{Path: copy.MediaPath})
				if err != nil {
					// As in resolve, only a failure is a read outcome; the copy keeps its message
					// even when the failure stops the read.
					stop := s.observeResolution(&resolution{copy: copy, err: err})
					if err := s.runner.observeReadFailure(ctx, copy, err); err != nil {
						yield(readplan.Keyed{}, err)
						return
					}
					err = &restoreItemError{fmt.Errorf("read Restore Media start failed, %w", err)}
					if err := s.recordFailure(ctx, copy, err); err != nil {
						yield(readplan.Keyed{}, err)
						return
					}
					if stop != nil {
						yield(readplan.Keyed{}, stop)
						return
					}
					continue
				}

				// The device answered, so the run of consecutive I/O failures ends here.
				_ = s.observeResolution(&resolution{copy: copy})
			}
			if !yield(readplan.Keyed{ID: copy.ID, Key: key}, nil) {
				return
			}
		}
	}
	sequence, err := readplan.Sort(ctx, s.runner.exe.Paths().Work, reason, keys)
	if err != nil {
		return err
	}
	s.session.ReadOrderPlanned(entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, reason)
	s.runner.logger.WithContext(ctx).WithField("read_order", reason).
		WithField("planning_ns", time.Since(started).Nanoseconds()).Info("Restore read order prepared")
	s.sequence, s.readStarted = sequence, time.Now()
	return nil
}

func (s *copyItems) readSpans(ctx context.Context, provider media.ReadOrderProvider) iter.Seq2[readplan.Span, error] {
	return func(yield func(readplan.Span, error) bool) {
		for copy, err := range s.pendingCopies(ctx) {
			if err != nil {
				yield(readplan.Span{}, err)
				return
			}
			span := readplan.Span{ID: copy.ID}
			if ranges, known := provider.Ranges(copy.readRequest()); known {
				span.Ranges = ranges
			}
			if !yield(span, nil) {
				return
			}
		}
	}
}

// pendingCopies yields this Media's pending copies that must be read, in the frozen baseline order
// through indexed keysets, independently of execution page size. Reused outputs do not move the
// Tape, so they settle before any order is chosen; ordinary reads perform this same check when
// their next page is resolved.
func (s *copyItems) pendingCopies(ctx context.Context) iter.Seq2[*copyCandidate, error] {
	return func(yield func(*copyCandidate, error) bool) {
		var cursorOrder []byte
		var cursorPath string
		var cursorID int64
		for {
			page, err := s.runner.loadCopyRows(ctx, s.mediaID, cursorOrder, cursorPath, cursorID, batchSize)
			if err != nil {
				yield(nil, err)
				return
			}
			if len(page) == 0 {
				return
			}
			copies, err := s.pageCandidates(ctx, page)
			if err != nil {
				yield(nil, err)
				return
			}
			for _, copy := range copies {
				reused, err := s.reuseOutput(ctx, copy)
				if err != nil {
					if err := s.recordFailure(ctx, copy, err); err != nil {
						yield(nil, err)
						return
					}
					continue
				}
				if reused {
					continue
				}
				if !yield(copy, nil) {
					return
				}
			}
			last := page[len(page)-1]
			cursorOrder, cursorPath, cursorID = last.PlacementOrder, last.PlacementPath, last.ID
		}
	}
}

// hasUnorderedCopies reports whether a pending copy of the Media with content has no recorded order
// key; an empty file has none and reads before the others, so it never forces a sort by itself.
func (a *jobRestoreRunner) hasUnorderedCopies(ctx context.Context, mediaID int64) (bool, error) {
	var ids []int64
	if err := a.db.WithContext(ctx).Model(&Copy{}).Joins("JOIN files ON files.item_id = copies.item_id").
		Where("copies.status = ? AND copies.media_id = ? AND copies.placement_order = X'' AND files.size > 0",
			entity.CopyStatus_COPY_STATUS_PENDING, mediaID).Limit(1).Pluck("copies.id", &ids).Error; err != nil {
		return false, fmt.Errorf("query unordered Restore copies failed, media_id=%d, %w", mediaID, err)
	}
	return len(ids) != 0, nil
}

func (s *copyItems) nextCandidates(ctx context.Context, limit int) ([]*copyCandidate, error) {
	// Bound SQL membership and frozen File joins independently of the engine handoff size.
	limit = min(limit, batchSize)

	// Rebuilds that need no Media read out of the scratch directories.
	if s.mediaID == scratchMediaID {
		rows, err := s.runner.loadReadyRows(ctx, s.cursorID, limit)
		if err != nil {
			return nil, err
		}
		copies, err := s.pageCandidates(ctx, rows)
		for _, copy := range copies {
			copy.MediaID = scratchMediaID
		}
		return copies, err
	}

	// Media without a cost plan retain their ordinary indexed manifest query.
	if s.sequence == nil {
		copies, err := s.runner.loadCopyRows(ctx, s.mediaID, s.cursorOrder, s.cursorPath, s.cursorID, limit)
		if err != nil {
			return nil, err
		}
		return s.pageCandidates(ctx, copies)
	}

	// Consume fixed ranks even when a prior result made an indexed candidate no longer pending.
	for !s.exhausted {
		ids, err := s.sequence.Next(ctx, limit)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			s.exhausted = true
			return nil, s.sequence.Close()
		}
		var copies []*Copy
		if err := s.runner.db.WithContext(ctx).
			Where("media_id = ? AND status = ? AND held = ? AND id IN ?", s.mediaID, entity.CopyStatus_COPY_STATUS_PENDING, false, ids).
			Find(&copies).Error; err != nil {
			return nil, fmt.Errorf("query Restore execution page failed, %w", err)
		}
		if len(copies) == 0 {
			continue
		}

		// SQL membership has no order guarantee; restore the sequence before joining frozen File facts.
		byID := make(map[int64]*Copy, len(copies))
		for _, copy := range copies {
			byID[copy.ID] = copy
		}
		ordered := make([]*Copy, 0, len(copies))
		for _, id := range ids {
			if copy := byID[id]; copy != nil {
				ordered = append(ordered, copy)
			}
		}
		return s.pageCandidates(ctx, ordered)
	}
	return nil, nil
}

// pageCandidates joins a page of candidates with their Files and checks the destination again for them.
func (s *copyItems) pageCandidates(ctx context.Context, copies []*Copy) ([]*copyCandidate, error) {
	if len(copies) == 0 {
		return nil, nil
	}
	outputs, err := s.runner.exe.OpenRestoreOutputs(ctx, s.runner.destination)
	if err != nil {
		return nil, err
	}
	s.outputs = outputs
	return s.runner.copyCandidates(ctx, copies)
}

func (s *copyItems) advance(copy *copyCandidate) {
	s.cursorOrder = copy.StorageOrder
	s.cursorPath = copy.MediaPath
	s.cursorID = copy.ID
}

// reuseOutput settles verified local content without moving the Tape. A complete plan calls
// it before assigning ranks; ordinary paging calls it during resolution. Each checks only once.
func (s *copyItems) reuseOutput(ctx context.Context, copy *copyCandidate) (bool, error) {
	// What the Media adds to a rebuild is not the output.
	if copy.rebuild != nil && s.mediaID != scratchMediaID {
		return false, nil
	}

	// The attempt checked what earlier ones staged before it began to read. A ready output retains its
	// owning Media finalization obligation.
	output := copy.file
	if output.staged() {
		if output.OutputReadMediaID != s.mediaID {
			return false, unfinalized(output.OutputReadMediaID)
		}
		return true, nil
	}

	// Reuse only verified native outputs without reading Media again.
	matched, exists, err := s.runner.outputMatches(ctx, s.outputs, copy.TargetPath, copy.Signature, copy.Size)
	if err != nil {
		return false, err
	}
	if matched {
		if output.OutputReadMediaID != 0 && output.OutputReadMediaID != s.mediaID {
			return false, unfinalized(output.OutputReadMediaID)
		}
		return true, s.runner.stageOutput(ctx, copy, copy.Signature, copy.Size, false)
	}

	// Other content at an unclaimed name is a conflict decided when the output is created; a
	// claimed path holds only this Job's empty output until the engine replaces it.
	if exists && output.OutputReadMediaID != 0 && !s.runner.emptyOutput(copy.TargetPath) {
		return false, &restoreItemError{usertext.With(fmt.Errorf("reserved Restore output changed: %q", copy.TargetPath), "A different file is at the output path %q. Move that file. Then load the same Media again.", copy.TargetPath)}
	}

	return false, nil
}

// unfinalized reports an output whose bytes another read wrote and did not finalize. It ends only this file,
// since each side finishes its own files.
func unfinalized(mediaID int64) error {
	if mediaID == scratchMediaID {
		return &restoreItemError{usertext.With(errors.New("pending Restore output is a finished rebuild; restore without Media completes it"), "YATM already rebuilt this file but did not complete it. Use Restore without Media.")}
	}
	return &restoreItemError{usertext.With(fmt.Errorf("pending Restore output requires finalization of Media %d", mediaID), "A different Media wrote this file and did not complete it. Load that Media again.")}
}

// resolve binds one pending read without repeating output checks already done by complete planning.
func (s *copyItems) resolve(ctx context.Context, copy *copyCandidate) (transfer.Item, error) {
	if copy.rebuild != nil && s.mediaID != scratchMediaID {
		return s.contribution(copy), nil
	}
	if s.sequence == nil {
		reused, err := s.reuseOutput(ctx, copy)
		if err != nil || reused {
			return nil, err
		}
	}

	// Bind the frozen on-Media path without using an endpoint identifier as a filesystem path.
	var rebuild *rebuildSource
	var source media.SourceRef
	var err error
	if copy.rebuild != nil {
		rebuild, source = s.rebuiltSource(copy)
	} else if source, err = s.session.Source(copy.readRequest()); err == nil {
		err = source.Validate()
	}
	if err != nil {
		// A candidate this attempt cannot reach is observed and reported exactly as a
		// failed read is.
		if recordErr := s.runner.observeReadFailure(ctx, copy, err); recordErr != nil {
			return nil, errors.Join(err, recordErr)
		}
		s.unresolved = &resolution{copy: copy, err: err}
		return nil, &restoreItemError{fmt.Errorf("resolve Restore Media source failed, path=%q, %w", copy.MediaPath, err)}
	}
	// Create and record the output before the engine enters its transfer lifecycle.
	if err := s.runner.claimOutput(ctx, s.outputs, copy); err != nil {
		return nil, err
	}
	if err := s.runner.beginOutput(ctx, copy); err != nil {
		return nil, err
	}
	return &copyJob{
		BoundSource: media.NewBoundSource(copy.MediaPath, source, copy.StorageMetadata, copy.Size, nil),
		target:      s.runner.restoreTarget(copy.TargetPath), copy: copy, rebuild: rebuild,
	}, nil
}

func (s *copyItems) recordFailure(ctx context.Context, copy *copyCandidate, err error) error {
	// Planning and execution share item-local reporting; cancellation/device failures stop both.
	var local *restoreItemError
	if !errors.As(err, &local) {
		return err
	}
	if recordErr := s.runner.recordItemFailure(ctx, copy, err); recordErr != nil {
		return errors.Join(err, recordErr)
	}
	if s.failure == nil {
		s.failure = err
	}
	return nil
}

func (a *jobRestoreRunner) observeReadFailure(ctx context.Context, copy *copyCandidate, readErr error) error {
	// Only item-local, definite failures become health facts; interruption and device loss remain attempt errors.
	if media.IsReadUnavailable(readErr) {
		return nil
	}
	if health, decided := failedHealth(readErr); decided {
		return a.recordHealth(ctx, copy, health)
	}
	if !media.IsReadIOError(readErr) {
		return nil
	}

	// An I/O error does not decide the copy's health. It stays a candidate, but not the file's only hope.
	return a.db.WithContext(ctx).Model(&Copy{}).Where("id = ?", copy.ID).Update("failed", true).Error
}

// recordHealth keeps what reading one copy showed until the Media's session finalizes and it is published.
func (a *jobRestoreRunner) recordHealth(ctx context.Context, copy *copyCandidate, health entity.PositionHealth) error {
	return a.db.WithContext(ctx).Model(&Copy{}).Where("id = ?", copy.ID).Updates(map[string]any{
		"health_pending": true,
		"health_detail":  &entity.RestoreCopyHealth{Status: health, CheckedAtNs: time.Now().UnixNano()},
		"failed":         health != entity.PositionHealth_POSITION_HEALTH_HEALTHY,
	}).Error
}

// storeCompletion persists one finished item through the results callback, so a Media attempt
// has exactly one place that records transfer outcomes.
func (a *jobRestoreRunner) storeCompletion(
	ctx context.Context,
	job *copyJob,
	result transfer.Result,
) error {
	if cause := copyFailure(result); job.rebuild != nil && cause != nil {
		// A rebuild has no copy whose health its failure shows, but maybe a source to replace.
		if err := a.rebuildFailed(ctx, job, cause); err != nil {
			return err
		}
		if job.contributes() {
			return itemFailure(cause)
		}
		a.releaseOutput(ctx, job.copy)
		if job.rebuild.failure == nil && media.IsDecodeFailure(cause) {
			cause = fmt.Errorf("%w, %w", errRebuildDiffers, cause)
		}
		return itemFailure(cause)
	}
	if result.Err != nil {
		// The engine could not process the item or abandoned it during a graceful stop: the copy
		// keeps its PENDING status and the attempt reports why.
		if err := a.observeReadFailure(ctx, job.copy, result.Err); err != nil {
			return err
		}
		a.releaseOutput(ctx, job.copy)
		return itemFailure(result.Err)
	}
	actual, damaged, err := a.completeCopy(ctx, job, result)
	if err != nil {
		a.releaseOutput(ctx, job.copy)
		if errors.Is(err, errRebuildDiffers) {
			err = errors.Join(err, a.rebuildFailed(ctx, job, err))
		}
		return err
	}
	// Staged verified bytes carry the version's metadata, which a later attempt compares instead of rereading.
	if !damaged && job.copy.FileVersionID != 0 {
		// The output's result logs a bit that is left out, since every output gets one.
		if _, err := a.restoreMetadata(job.copy.TargetPath, job.copy.Mode, job.copy.MtimeNS); err != nil {
			return itemFailure(fmt.Errorf("restore output metadata failed, path=%q, %w", job.copy.TargetPath, err))
		}
	}
	// The staged facts come from the engine's real transferred bytes, never from a reread target.
	if err := a.stageOutput(ctx, job.copy, actual, result.Size, damaged); err != nil {
		return err
	}
	// The per-file completion line stays where the item's outcome is known, so a stopped attempt
	// logs exactly the files whose results it recorded.
	a.logger.WithContext(ctx).Infof("restore file finished, source=%q size=%d", job.Source(), result.Size)
	return nil
}

// itemFailure describes an item the engine did not transfer, preserving the original error.
type restoreItemError struct{ error }

func (e *restoreItemError) Unwrap() error { return e.error }

func itemFailure(err error) error {
	return &restoreItemError{err}
}

func (a *jobRestoreRunner) recordItemFailure(ctx context.Context, copy *copyCandidate, err error) error {
	// Preserve a per-file explanation without resetting ready outputs or other candidates.
	var output []File
	if writeErr := a.db.WithContext(ctx).Where("item_id = ? AND result_completed = ?", copy.ItemID, false).Limit(1).Find(&output).Error; writeErr != nil {
		return writeErr
	}
	if len(output) != 0 {
		detail := proto.Clone(output[0].ResultDetail).(*entity.RestoreResultDetail)
		if detail == nil {
			detail = &entity.RestoreResultDetail{}
		}
		detail.Message = usertext.Describe(err)
		if writeErr := a.db.WithContext(ctx).Model(&File{}).Where("item_id = ?", copy.ItemID).Update("result_detail", detail).Error; writeErr != nil {
			return writeErr
		}
	}
	a.logger.WithContext(ctx).WithError(err).Warnf("Restore file failed, media_path=%q", copy.MediaPath)
	return nil
}

// completeCopy validates one transfer completion against the frozen candidate. It reports
// the signature of the transferred bytes and whether they are damaged and still eligible for
// Restore, and returns an error only when the completion carries no verified output for this candidate.
func (a *jobRestoreRunner) completeCopy(
	ctx context.Context,
	job *copyJob,
	result transfer.Result,
) ([]byte, bool, error) {
	copy := job.copy

	if len(result.Targets) != 1 {
		return nil, false, itemFailure(fmt.Errorf("restore file did not finish, media_path=%q", copy.MediaPath))
	}
	target := &result.Targets[0]
	if target.Err != nil {
		// A source that fails while it is read reports through its target.
		if media.IsDecodeFailure(target.Err) || errors.Is(target.Err, transfer.ErrSourceRead) && media.IsReadIOError(target.Err) {
			if err := a.observeReadFailure(ctx, copy, target.Err); err != nil {
				return nil, false, err
			}
		}
		// Target errors keep their identity, so an exhausted destination stays recognizable.
		return nil, false, itemFailure(fmt.Errorf("restore target failed, media_path=%q, %w", copy.MediaPath, target.Err))
	}
	if filepath.Clean(target.Path) != a.restoreTarget(copy.TargetPath) {
		return nil, false, itemFailure(fmt.Errorf("restore copy result path mismatch, media_path=%q", copy.MediaPath))
	}
	if len(result.SHA256) != 32 {
		return nil, false, itemFailure(fmt.Errorf("Restore returned invalid content hash, media_path=%q", copy.MediaPath))
	}

	// Record the read outcome before deciding whether its bytes may be published.
	// The signature of what was read decides health: equal to the recorded one is healthy, any other
	// damaged.
	actual, err := entity.NewFileSignature(result.SHA256, result.Size)
	if err != nil {
		return nil, false, itemFailure(fmt.Errorf("Restore returned invalid content signature, media_path=%q, %w", copy.MediaPath, err))
	}
	damaged := !bytes.Equal(actual, copy.Signature)
	if copy.rebuild != nil {
		// The copy that could not be used keeps its recorded health.
		if !damaged {
			return actual, false, nil
		}
		if err := a.removeOutput(copy); err != nil {
			return nil, false, itemFailure(errors.Join(errRebuildDiffers, err))
		}
		return nil, false, itemFailure(fmt.Errorf("%w, media_path=%q", errRebuildDiffers, copy.MediaPath))
	}
	health := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	if damaged {
		health = entity.PositionHealth_POSITION_HEALTH_DAMAGED
	}
	if err := a.recordHealth(ctx, copy, health); err != nil {
		return nil, false, err
	}
	if !damaged {
		return actual, false, nil
	}
	if a.allowDamaged {
		// A rebuild gives the selected content, so damaged bytes wait until none is possible.
		rebuilt, err := a.canRebuild(ctx, copy)
		if err != nil {
			return nil, false, err
		}
		if !rebuilt {
			return actual, true, nil
		}
	}

	// The engine owns interrupted-target cleanup, and a
	// rejected mismatch is removed so the same operation can retry it.
	mismatch := usertext.With(fmt.Errorf("restore file checksum mismatch, media_path=%q", copy.MediaPath), "The copy on this Media is damaged. YATM did not restore the file. Use another copy, or allow damaged copies in a new Restore.")
	return nil, false, itemFailure(errors.Join(mismatch, a.removeOutput(copy)))
}

// removeOutput removes an output whose content was refused.
func (a *jobRestoreRunner) removeOutput(copy *copyCandidate) error {
	if err := os.Remove(a.restoreTarget(copy.TargetPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
