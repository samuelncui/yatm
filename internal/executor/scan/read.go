package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/media/readplan"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// contentStream owns the content phase's manifest paging and its shared result writer. It is the
// results callback of one transfer run: every outcome is validated against its own entry and handed to
// the writer, which persists the batch outside the read pipeline, so the callback never waits for
// a database write. The engine owns the result queue and the batch.
type contentStream struct {
	runner *runner
	scope  *Scope
	source *contentSource
	ctx    context.Context

	page        []*Entry
	index       int
	cursor      int64
	cursorOrder []byte
	cursorPath  string

	// writer persists the results the callback accepts. It is the phase's only persistence path,
	// and its terminal error is what the phase reports.
	writer *executor.ResultWriter[contentWrite]
	// failures stops the read once files fail with I/O errors too many times in a row.
	failures mediapkg.ReadFailures

	// lock guards the run counters.
	lock      sync.Mutex
	processed int64
	readBytes int64
	// stopped is the first stop the results callback returned.
	stopped error

	// totals is the attempt's durable denominator and completed base, read before the engine starts.
	totals contentTotals
	// settled tells a following Preview which rows have saved content facts; nil without Preview.
	settled *settledRows

	pageLimit    int
	orderChecked bool
	sequence     *readplan.Sequence
	readStarted  time.Time
}

// contentWrite is one result waiting for the writer: a validated manifest row, or an item failure
// the callback could not accept as a content result.
type contentWrite struct {
	row   *Entry
	cause error
	// loaded removes the row's result contribution as it was read from the manifest.
	loaded resultCounts
}

// contentItem is one manifest entry as a transfer item. It carries its own row, which is the state
// the results callback recovers by asserting Result.Job back to this type.
type contentItem struct {
	*Entry
	// BoundSource binds the row's Media or original-file source once the item is resolved.
	*mediapkg.BoundSource
	// stored hashes the stored bytes of a compressed copy as the engine decodes them.
	stored mediapkg.StoredHash
	// loaded removes the row's result contribution before the content stage changes it.
	loaded resultCounts
}

func newContentItem(row *Entry) *contentItem {
	item := &contentItem{Entry: row}
	item.loaded.add(row, -1)
	return item
}

func (i *contentItem) Targets() []string { return nil }

// bind attaches the resolved source of the row's copy; the stored bytes of a compressed copy are
// hashed as the engine decodes them.
func (i *contentItem) bind(ref mediapkg.SourceRef) {
	i.BoundSource = mediapkg.NewBoundSource(i.Path, ref, i.ObservedDetail.GetStorage(), i.ObservedSize, &i.stored)
}

// observeStored records on the row the signature of the stored bytes of a compressed copy that a
// decoding read hashed itself, so a result that is applied keeps what the read saw. A read that
// hashed nothing leaves the row as the listing made it: with the stored bytes' hash that a fresh
// marker holds (recordMarkedStored), or with none.
func (i *contentItem) observeStored() {
	signature := i.stored.Signature()
	if signature == nil {
		return
	}
	storage := proto.Clone(i.observed().GetStorage()).(*entity.StorageMetadata)
	storage.StoredSignature = signature
	i.observed().Storage = storage
}

// Indexed Preview input can contain originals from several Locations in one transfer stream.
type indexedContentItem struct {
	*contentItem
	mode transfer.ReadMode
}

func (i *indexedContentItem) ReadMode() transfer.ReadMode { return i.mode }

// newContentStream opens the content phase's manifest stream. The writer is created first, so an
// invalid execution setting fails before the engine can read anything.
func newContentStream(
	ctx context.Context, r *runner, scope *Scope, source *contentSource, settings *entity.JobExecutionSettings,
) (*contentStream, error) {
	stream := &contentStream{
		runner: r, scope: scope, source: source, ctx: ctx, pageLimit: int(settings.GetReadBatch()),
	}
	// A write survives the operator's stop: a cancelled attempt still persists what it reported.
	// The engine owns the result queue and the batch, so the phase passes its write limits to the engine
	// in readContent instead of queueing results itself.
	writer, err := executor.NewResultWriter(context.WithoutCancel(ctx), stream.writeBatch)
	if err != nil {
		return nil, err
	}
	stream.writer = writer
	return stream, nil
}

func (r *runner) readContent(ctx context.Context, config *Config, scope *Scope, source *contentSource, settled *settledRows) error {
	// Durable rows remain the authority for work earlier attempts completed. Read this attempt's
	// denominator and completed base once and publish them before the phase becomes observable, so
	// a request that sees the content phase always reads the attempt's snapshot instead of querying.
	totals, err := r.readContentTotals(ctx, scope)
	if err != nil {
		return err
	}
	r.inflightBytes.Store(0)
	defer r.inflightBytes.Store(0)

	// Reuse the limits frozen when this attempt was admitted.
	settings, err := executor.JobExecutionSettings(ctx)
	if err != nil {
		return err
	}
	// Start timing before the engine can read the first bytes or report its first progress event.
	stream, err := newContentStream(ctx, r, scope, source, settings)
	if err != nil {
		return err
	}
	// The writer drains accepted results on every return path, including a phase that returns
	// before it ever feeds the engine. Close is idempotent, so the run path below reads its error again.
	defer func() { _ = stream.writer.Close() }()
	stream.totals, stream.settled = totals, settled
	r.publishContentStage(stream)

	// Reading is the only Scan phase that can expose transfer throughput.
	r.setPhase(entity.JobPhase_JOB_PHASE_PROCESSING_CONTENT)
	// The work path opens the stage window before the engine can report its first sample.
	r.sampleContentStage()

	// Cache-only misses remain unknown; they must never reach the engine's hashing fallback.
	if !readsContent(config) {
		return nil
	}
	options := []transfer.Option{
		transfer.WithHashPolicy(source.hash),
		transfer.WithLogger(r.logger),
		transfer.WithEventHandler(stream.eventHandler()),
	}
	options = append(options, r.exe.TransferOptions(settings, executor.SessionBuffers(settings, source.session))...)
	options = append(options, source.options...)
	// An invalid stored setting is an option error, so it fails before the attempt opens a window.
	engine, err := transfer.NewStream(ctx, stream.onResults, options...)
	if err != nil {
		return err
	}
	progress := r.getProgress()
	progress.StartSession()
	runErr := stream.consume(ctx, engine)

	// Drain before the progress checkpoint: every accepted result is persisted, including the ones
	// a graceful stop left in flight. A source error cannot hide a later persistence failure.
	writeErr := stream.writer.Close()
	if runErr == nil {
		runErr = writeErr
	} else if writeErr != nil && !errors.Is(runErr, writeErr) {
		runErr = errors.Join(runErr, writeErr)
	}
	// The engine's own error is the first that ended its run. The failure of a content endpoint, such as a tar
	// member, is one, while that of an ordinary file is only its item's result. So the stop the callback
	// decided joins an error that does not hold it. A failed write fails the read whatever stopped it,
	// because accepted results were not all persisted.
	if stopped := stream.stopCause(); stopped != nil && writeErr == nil && !errors.Is(runErr, stopped) {
		runErr = errors.Join(runErr, stopped)
	}
	readBytes, processed := stream.counters()
	progress.UpdateSessionCurrent(readBytes, processed)
	progress.CommitSession()
	r.inflightBytes.Store(0)
	if ctx.Err() != nil {
		// A stopped attempt reports the operator's cancellation even when the pipeline failed.
		if runErr == nil {
			return ctx.Err()
		}
		if errors.Is(runErr, ctx.Err()) {
			return runErr
		}
		return errors.Join(ctx.Err(), runErr)
	}
	return runErr
}

func (s *contentStream) consume(ctx context.Context, engine *transfer.StreamCopyer) (rerr error) {
	// Release the disposable route only after the engine has drained every accepted source; a complete
	// planned read logs its realized time beside the estimates.
	defer func() {
		rerr = executor.CloseReadOrder(ctx, s.runner.logger, "Scan", s.sequence, s.readStarted, rerr)
	}()
	return mediapkg.RunCopyPages(ctx, engine, &s.failures, s.nextPage)
}

// onResults validates one batch of results and hands what it accepts to the writer. It performs no
// I/O and never waits for a database write: it only hands the results to the shared writer, and a
// full queue is the one place where it blocks. The recorded write error is what stops the feed,
// exactly like a caller cancellation: items already past the read stage still finish, and the
// items still inside the read pipeline are delivered as failures with this error.
func (s *contentStream) onResults(results []transfer.Result) error {
	batch := make([]contentWrite, 0, len(results))
	var stop error
	for _, result := range results {
		var item *contentItem
		switch value := result.Job.(type) {
		case *contentItem:
			item = value
		case *indexedContentItem:
			item = value.contentItem
		default:
			continue
		}
		unopened := item.Unopened()
		if unopened {
			// A copied stop cause is an attempt error; it cannot observe the unopened member's health.
			result.Err = errors.Join(mediapkg.ErrReadUnavailable, result.Err)
		}
		// The file that reaches the limit keeps its own finding; the limit then stops the feed. The
		// first stop is kept.
		if err := s.failures.Observe(result.Job, result.Err); err != nil && stop == nil {
			stop = err
		}
		accepted, ok := s.accept(item.Entry, result)
		if !ok || unopened {
			// An unopened member stays unread: its stop is the one that left it unopened.
			continue
		}
		// Only the failure the engine reported can end the read; a result Scan cannot record, such as a
		// modification time it cannot represent, is the file's own.
		if err := s.source.stop(item, result.Err); err != nil {
			if stop == nil {
				stop = err
			}
			// A failure that shows the device is gone is no file's finding; the member whose own
			// failure ended the read keeps that failure as its finding.
			if mediapkg.IsReadUnavailable(accepted.cause) {
				s.runner.logFileFailure(item.Entry, err)
				continue
			}
		}
		if result.Err == nil {
			item.observeStored()
		}
		accepted.loaded = item.loaded
		batch = append(batch, accepted)
	}
	s.noteStop(stop)
	if err := s.writer.Enqueue(batch...); err != nil {
		return err
	}
	return stop
}

// noteStop keeps the first stop the callback returned, which the engine may not report as its own error.
func (s *contentStream) noteStop(stop error) {
	if stop == nil {
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.stopped == nil {
		s.stopped = stop
	}
}

// nextPage returns the next manifest page in deterministic physical read order. Paging preserves
// Tape locality without loading the whole manifest.
func (s *contentStream) nextPage(ctx context.Context) ([]transfer.Item, error) {
	// Optional setup remains inside the feed owner, so even preparation failure drains the engine.
	if !s.orderChecked {
		s.orderChecked = true
		if err := s.prepareSequence(ctx); err != nil {
			return nil, err
		}
	}
	if s.sequence != nil {
		return s.nextOrderedPage(ctx)
	}

	// Ordinary manifest reads bind each row's source before the source turns the page into items.
	rows := make([]*contentItem, 0, s.pageLimit)
	for len(rows) < s.pageLimit {
		row, err := s.nextRow(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		item := newContentItem(row)
		ref, err := s.source.bind(item)
		if err != nil {
			return nil, err
		}
		item.bind(ref)
		rows = append(rows, item)
	}
	if len(rows) == 0 {
		return nil, io.EOF
	}
	items, err := s.source.items(ctx, rows)
	if err != nil {
		return nil, err
	}
	// Only ID order lets Preview follow the read; a source paged by storage orders by storage.
	if !s.source.byStorage {
		ids := make([]int64, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		s.settled.submit(ids)
	}
	return items, nil
}

// nextRow returns the next manifest row in deterministic physical read order. Paging preserves
// Tape locality without loading the whole manifest.
func (s *contentStream) nextRow(ctx context.Context) (*Entry, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.index >= len(s.page) {
			var err error
			s.page, err = s.loadPage(ctx, s.pageLimit)
			s.index = 0
			if err != nil {
				return nil, err
			}
			if len(s.page) == 0 {
				return nil, io.EOF
			}
		}
		row := s.page[s.index]
		s.index++
		s.cursor = row.ID
		s.cursorOrder = row.ObservedOrder
		s.cursorPath = row.Path
		if row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED {
			continue
		}
		return row, nil
	}
}

// loadPage preserves the SQL baseline; callers freeze its high-water before any permutation.
func (s *contentStream) loadPage(ctx context.Context, limit int) ([]*Entry, error) {
	query := s.runner.scopeQuery(ctx, s.scope).Where("published = ?", false)
	order := "id"
	if s.source.byStorage {
		// The unary plus and the lower bound make SQLite read a page through the index of the storage
		// order; the index of unread entries would sort all of them again for every page.
		query, order = query.Where("+observed_unread = ?", true), "observed_order, path, id"
		if s.cursor > 0 {
			query = query.Where("observed_order >= ? AND (observed_order > ? OR path > ? OR (path = ? AND id > ?))",
				s.cursorOrder, s.cursorOrder, s.cursorPath, s.cursorPath, s.cursor)
		}
	} else {
		query = query.Where("observed_unread = ? AND id > ?", true, s.cursor)
	}
	var page []*Entry
	if err := query.Order(order).Limit(limit).Find(&page).Error; err != nil {
		return nil, err
	}
	return page, nil
}

func (s *contentStream) prepareSequence(ctx context.Context) error {
	// Independent input traversal leaves a complete manifest fallback available after a soft stop.
	sequence, err := s.source.plan(ctx, func(provider mediapkg.ReadOrderProvider) iter.Seq2[readplan.Span, error] {
		return s.readSpans(ctx, provider)
	})
	if err != nil {
		return err
	}
	s.sequence, s.readStarted = sequence, time.Now()
	return nil
}

func (s *contentStream) readSpans(ctx context.Context, provider mediapkg.ReadOrderProvider) iter.Seq2[readplan.Span, error] {
	return func(yield func(readplan.Span, error) bool) {
		// A private keyset cursor leaves the original LOGICAL stream intact after a soft budget stop.
		cursor := &contentStream{runner: s.runner, scope: s.scope, source: s.source}
		for {
			page, err := cursor.loadPage(ctx, batchSize)
			if err != nil {
				yield(readplan.Span{}, err)
				return
			}
			if len(page) == 0 {
				return
			}
			last := page[len(page)-1]
			cursor.cursor, cursor.cursorOrder, cursor.cursorPath = last.ID, last.ObservedOrder, last.Path
			for _, row := range page {
				if row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED {
					continue
				}
				request := mediapkg.ReadRequest{Path: row.Path, Storage: row.storage(), StoredSize: row.ObservedStoredSize}
				if _, err := s.source.bind(newContentItem(row)); err != nil {
					yield(readplan.Span{}, err)
					return
				}

				// Geometry belongs to Media, independently of native paths.
				ranges, available := provider.Ranges(request)
				if !available {
					ranges = nil
				}
				if !yield(readplan.Span{ID: row.ID, Ranges: ranges}, nil) {
					return
				}
			}
		}
	}
}

func (s *contentStream) loadOrderedPage(ctx context.Context) ([]*Entry, error) {
	// The fixed route names existing manifest rows; only this handoff page needs hydration.
	ids, err := s.sequence.Next(ctx, min(s.pageLimit, mediapkg.ReadOrderMaxItems))
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, io.EOF
	}
	var page []*Entry
	if err := s.runner.scopeQuery(ctx, s.scope).
		Where("id IN ? AND observed_unread = ? AND published = ? AND matched_change != ?", ids, true, false,
			entity.ScanChange_SCAN_CHANGE_REMOVED).Limit(len(ids)).Find(&page).Error; err != nil {
		return nil, fmt.Errorf("load Scan planned content page failed, %w", err)
	}
	rows := make(map[int64]*Entry, len(page))
	for _, row := range page {
		rows[row.ID] = row
	}
	selected := make([]*Entry, 0, len(page))
	for _, id := range ids {
		if row := rows[id]; row != nil {
			selected = append(selected, row)
		}
	}
	return selected, nil
}

func (s *contentStream) nextOrderedPage(ctx context.Context) ([]transfer.Item, error) {
	for {
		page, err := s.loadOrderedPage(ctx)
		if err != nil {
			return nil, err
		}

		// Bind only the bounded handoff page; planning preflight never retained content endpoints.
		rows := make([]*contentItem, 0, len(page))
		for _, row := range page {
			item := newContentItem(row)
			ref, err := s.source.bind(item)
			if err != nil {
				return nil, err
			}
			item.bind(ref)
			rows = append(rows, item)
		}
		if len(rows) > 0 {
			return s.source.items(ctx, rows)
		}
	}
}

// accept validates one transfer result, updates the in-memory entry and returns the result to persist.
// It performs no I/O beyond the in-memory validation and no database write, so a slow consumer can
// never stall the read pipeline. The second value is false for an item that has no result to
// persist, which is what a graceful stop abandons.
func (s *contentStream) accept(row *Entry, result transfer.Result) (contentWrite, bool) {
	// An item the engine could not process, and an item a graceful stop abandoned, arrive as failures.
	if result.Err != nil {
		return s.failed(row, result.Err)
	}
	// The hash policy decides whether the engine may answer from the cache instead of an actual read.
	if len(result.SHA256) != 32 {
		return s.failed(row, fmt.Errorf("Scan transfer result has no SHA-256"))
	}
	mtime, err := entity.Nanoseconds(result.ModTime)
	if err != nil {
		return s.failed(row, err)
	}
	// The read records what it observed and decides nothing about it; a Media read stamps the
	// content it read. A hash the engine answered from a cache entry, such as a compressed copy's marker,
	// was not read and is no check.
	row.ObservedSize = result.Size
	detail := row.observed()
	detail.Mode, detail.MtimeNs = uint32(result.Mode), mtime
	recordHash(row, result.SHA256)
	if s.source.stamps && !result.SignatureCacheHit {
		detail.CheckedAtNs = time.Now().UnixNano()
	}

	s.lock.Lock()
	s.processed++
	s.readBytes += result.Size
	s.lock.Unlock()
	return contentWrite{row: row}, true
}

// failed classifies one item the engine could not process at all. Items a graceful stop abandons arrive
// through the same callback; they are counted without inventing a per-file finding and without a
// result to persist.
func (s *contentStream) failed(row *Entry, cause error) (contentWrite, bool) {
	if errors.Is(cause, context.Canceled) || s.ctx.Err() != nil {
		s.lock.Lock()
		s.processed++
		s.lock.Unlock()
		return contentWrite{}, false
	}
	return contentWrite{row: row, cause: cause}, true
}

// recordReadError persists one file failure the read reported. A per-file failure persists a
// finding and continues; every other failure stops its scope by returning the cause.
func (s *contentStream) recordReadError(ctx context.Context, row *Entry, cause error) error {
	if err := s.runner.recordFileFailure(row, cause); err != nil {
		return err
	}
	if err := s.runner.saveEntries(ctx, []*Entry{row}, failedReadColumns...); err != nil {
		return err
	}
	s.lock.Lock()
	s.processed++
	s.lock.Unlock()
	return nil
}

// recordFileFailure is the read core's one rule for a failure while it enumerates, resolves or
// reads a file. Every failure reaches the Job log. A failure of that file alone becomes its
// MISSING or UNREADABLE finding on the row, which the caller persists; any other failure is
// returned to stop the scope (isFileReadFailure decides which). A Media's results callback and
// listing stop on a lost device before they reach this rule.
func (r *runner) recordFileFailure(row *Entry, cause error) error {
	r.logFileFailure(row, cause)
	if !isFileReadFailure(cause) {
		return cause
	}
	row.MatchedFinding = entity.ScanFinding_SCAN_FINDING_UNREADABLE
	if errors.Is(cause, os.ErrNotExist) {
		row.MatchedFinding = entity.ScanFinding_SCAN_FINDING_MISSING
	}
	detail := row.observed()
	detail.Failure, detail.CheckedAtNs, row.ObservedUnread = usertext.Describe(cause), time.Now().UnixNano(), false
	return nil
}

func (r *runner) logFileFailure(row *Entry, cause error) {
	r.logResult("Scan content file failed", time.Time{}, cause, logrus.Fields{"path": row.Path, "location_id": row.LocationID})
}

// writeBatch persists accepted results using bounded SQL statements independently of engine batches.
// The whole batch is persisted
// before the first classification or persistence failure is reported, so a failed run never loses
// the results it already reported.
func (s *contentStream) writeBatch(ctx context.Context, batch []contentWrite) error {
	rows := make([]*Entry, 0, len(batch))
	var saved resultCounts
	var failure error
	note := func(err error) {
		if err != nil && failure == nil {
			failure = err
		}
	}
	for _, item := range batch {
		// recordReadError decides whether an item failure is a per-file finding or a scope stop.
		if item.cause != nil {
			err := s.recordReadError(ctx, item.row, item.cause)
			if err == nil {
				s.settled.save([]int64{item.row.ID})
				results := item.loaded
				results.add(item.row, 1)
				s.runner.advanceResults(results)
			}
			note(err)
			continue
		}
		rows = append(rows, item.row)
		saved.merge(item.loaded)
	}
	if len(rows) == 0 {
		return failure
	}
	if err := s.runner.saveEntries(ctx, rows, readColumns...); err != nil {
		if failure == nil {
			return err
		}
		return errors.Join(failure, err)
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		s.logFinished(row)
		ids[i] = row.ID
		saved.add(row, 1)
	}
	s.runner.advanceResults(saved)
	s.settled.save(ids)
	return failure
}

func (s *contentStream) logFinished(row *Entry) {
	s.runner.logInfo("Scan content file finished", logrus.Fields{"path": row.Path, "location_id": row.LocationID, "bytes": row.ObservedSize})
}

func (s *contentStream) stopCause() error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.stopped
}

func (s *contentStream) counters() (int64, int64) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.readBytes, s.processed
}

// eventHandler keeps runtime progress observable for a single large file without publishing
// catalog revisions. Item failures arrive through the item callbacks instead.
func (s *contentStream) eventHandler() transfer.EventHandler {
	return func(event transfer.Event) {
		value, ok := event.(*transfer.EventUpdateProgress)
		if !ok {
			return
		}
		s.lock.Lock()
		processed, completedBytes := s.processed, s.readBytes
		s.lock.Unlock()
		s.runner.getProgress().UpdateSessionCurrent(value.Bytes, processed)
		inflight := value.Bytes - completedBytes
		if inflight < 0 {
			inflight = 0
		}
		s.runner.inflightBytes.Store(inflight)

		// The event that advances the work counters also samples the stage meter, so the estimate
		// no longer depends on a client polling and a hidden card cannot freeze it.
		s.runner.sampleContentStage()
	}
}

// reusableSignature reads the signature entry of one file and decides whether it is a reusable hash.
func reusableSignature(filename string) (signature.Entry, bool, error) {
	entry, status, err := signature.Read(filename)
	return cachedSignature(mediapkg.SignatureRead{Entry: entry, Status: status, Err: err})
}

// cachedSignature decides whether one read of a file's signature entry is a fresh plain hash. A
// missing, stale or malformed entry is a miss; an access failure is the file's error, so it never
// looks like unsigned success.
func cachedSignature(read mediapkg.SignatureRead) (signature.Entry, bool, error) {
	if errors.Is(read.Err, os.ErrNotExist) || errors.Is(read.Err, os.ErrPermission) ||
		mediapkg.IsReadIOError(read.Err) || mediapkg.IsReadUnavailable(read.Err) {
		return read.Entry, false, read.Err
	}
	fresh := read.Err == nil && read.Status == signature.Fresh && len(read.Entry.SHA256) == sha256.Size
	return read.Entry, fresh, nil
}
