package scan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	previewpkg "github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/previewprotocol"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// runScope runs the read of one scope. Which flow it is, an original-file Location, an Archive's
// companion Scan or a Media, is decided here once; each flow then composes the same steps:
// enumerate, read content, compare, Preview, and publish or finalize.
func (r *runner) runScope(ctx context.Context, config *Config, scope *Scope) (returnErr error) {
	// Keep acquisition, pipeline work and physical cleanup inside the scope's observable duration.
	started := time.Now()
	fields := logrus.Fields{"location_id": scope.LocationID, "device": deviceName(config.Spec), "path": scope.Path}
	r.logInfo("Scan scope started", fields)
	defer func() { r.logResult("Scan scope finished", started, returnErr, fields) }()

	switch {
	case config.Spec.GetTarget() != nil:
		return r.runMediaScope(ctx, config, scope)
	case config.IndexedInput:
		return r.runIndexedScope(ctx, config, scope)
	default:
		return r.runLocationScope(ctx, config, scope)
	}
}

// runLocationScope reads the original files of one Location, whose manifest indexing already
// completed, and publishes them when the Job asks.
func (r *runner) runLocationScope(ctx context.Context, config *Config, scope *Scope) error {
	local, err := r.openLocation(ctx, scope)
	if err != nil {
		return err
	}
	var device []transfer.DeviceOption
	if local.source.Config.GetUseMmap() {
		device = append(device, transfer.WithReadMode(transfer.ReadMapped))
	}
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	if err := r.readOriginals(ctx, config, scope, locationSource(config, device...), r.compareLocation); err != nil {
		return err
	}
	if config.Spec.ResultPolicy != entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS {
		return nil
	}
	r.setPhase(entity.JobPhase_JOB_PHASE_PUBLISHING_SOURCE)
	return local.publish(context.WithoutCancel(ctx), scope)
}

// runIndexedScope reads again the originals an Archive's companion Scan lists, which Preview needs.
func (r *runner) runIndexedScope(ctx context.Context, config *Config, scope *Scope) error {
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	return r.readOriginals(ctx, config, scope, r.indexedSource(config), r.compareIndexed)
}

// readOriginals composes the steps the flows over original files share. Preview follows the rows
// whose content facts this attempt already saved, so it overlaps content reading and comparison.
// Comparison relates whatever the read observed to what the Job knew before it, also when the read
// stopped early, so the entries a failed Scan retains report their classification.
func (r *runner) readOriginals(
	ctx context.Context, config *Config, scope *Scope, source *contentSource, compare func(context.Context, *Config, *Scope) error,
) error {
	previews := r.startPreviews(ctx, config, scope)
	defer previews.stop()
	if err := r.readContent(ctx, config, scope, source, previews.settled); err != nil {
		previews.stop()
		return errors.Join(err, compare(context.WithoutCancel(ctx), config, scope))
	}
	if err := previews.release(ctx, scope); err != nil {
		return err
	}
	if err := compare(context.WithoutCancel(ctx), config, scope); err != nil {
		return err
	}
	return previews.finish(ctx, config, scope)
}

// runMediaScope reads one Media. Its Session finalizes exactly once, and the Scan's line is
// recorded in the Job's Media record on any outcome.
func (r *runner) runMediaScope(ctx context.Context, config *Config, scope *Scope) (returnErr error) {
	defer r.recordMediaScan(ctx, config, scope, &returnErr)
	session, err := r.openSession(ctx, config)
	if err != nil {
		return err
	}
	return r.readMediaScope(ctx, config, scope, session)
}

// readMediaScope reads an open Session, finalizes it and applies the result while the device is
// still held. A read that stopped early, on an operator's stop or server shutdown, a device error,
// the read failure limit or a content endpoint member its Session cannot read past, compares what it
// read, as a complete read would, and finalizes the Session with the stop cause; only a Session that
// still confirms the medium lets that result count. What it read is then applied, its checkpoint
// records that, and the stop fails the Scan. A Preview failure, or a stop while Preview finishes,
// comes after a complete comparison, so the result is applied the same way before it fails the Scan.
// Any other failure applies nothing and fails the Scan, and the Session still finalizes with its cause.
func (r *runner) readMediaScope(ctx context.Context, config *Config, scope *Scope, session mediapkg.ReadSession) (returnErr error) {
	// Every return, and a panic, finalizes the Session exactly once with the cause, so the medium
	// is released.
	finalCtx := context.WithoutCancel(ctx)
	finalized := false
	defer func() {
		recovered := recover()
		if !finalized {
			cause := returnErr
			if recovered != nil {
				cause = fmt.Errorf("panic: %v", recovered)
			}
			_, err := session.Finalize(finalCtx, cause)
			returnErr = errors.Join(returnErr, err)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	readErr, previewErr, err := r.readMedia(ctx, config, scope, session)
	var kept error
	switch {
	case readErr != nil && keepsIncompleteRead(ctx, readErr):
		r.logResult("Scan read stopped before it reached every file; what it read is applied", time.Time{}, readErr,
			logrus.Fields{"unlisted": scope.Unlisted})
		kept = readErr
		err = r.compareMedia(finalCtx, config, scope)
	case readErr != nil:
		err = errors.Join(readErr, r.compareMedia(finalCtx, config, scope))
	}
	if err != nil {
		return errors.Join(kept, err)
	}
	// Physical identity finalization gates applying a Media Scan's result.
	r.setPhase(entity.JobPhase_JOB_PHASE_FINALIZING_MEDIA)
	finalized = true
	if err := r.finalizeMedia(finalCtx, session, kept); err != nil {
		return errors.Join(kept, err)
	}
	stopped := kept != nil
	kept = errors.Join(kept, previewErr)

	// A cancellation does not interrupt the apply halfway, and server shutdown waits for it.
	if err := r.applyResult(finalCtx, config, stopped); err != nil {
		return errors.Join(kept, err)
	}
	// The parity shards are no copies, so their health is recorded apart from the copies' transaction.
	if err := scope.series.apply(finalCtx); err != nil {
		return errors.Join(kept, err)
	}
	if kept == nil {
		return nil
	}

	// The checkpoint records that a stopped read's result is applied, and the stop fails the Scan.
	if err := r.exe.UpdateJobCheckpoint(finalCtx, r.job.ID, entity.JobStatus_JOB_STATUS_PREPARING, entity.JobStatus_JOB_STATUS_COMPLETED); err != nil {
		return errors.Join(kept, err)
	}
	return kept
}

// readMedia lists the Media, reads its content and compares it with the Library record. The listing of
// packed files reads their content as it passes over it, and the content read takes what is left. On a
// recorded Media series member it first checks the Media header and then the parity area, which lie before
// the files. readErr is the failure that stopped the checks, the listing or the content read before the
// comparison; previewErr is a Preview failure, or a stop while Preview finished, after a complete
// comparison; err is a comparison failure.
func (r *runner) readMedia(ctx context.Context, config *Config, scope *Scope, session mediapkg.ReadSession) (readErr, previewErr, err error) {
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	scope.series, err = r.openSeries(ctx, config, session)
	if err == nil && readsContent(config) {
		err = scope.series.readParityArea(ctx)
	}
	if err != nil {
		// Nothing was listed, so every recorded copy stays unread.
		scope.Skipped, scope.Unlisted = []SkippedEntry{{Path: ".", Reason: usertext.Describe(err)}}, true
		return err, nil, nil
	}
	if err := r.startListing(ctx, config); err != nil {
		return err, nil, nil
	}
	scope.Skipped, err = r.walkInventory(ctx, session, readsContent(config), chooseMediaRead(config, session))
	r.finishListing()
	// A listing that skipped an entry or stopped, however it ended, leaves the recorded copies it
	// did not report unread, never gone. A skipped entry does not stop the content read of the
	// files that were listed.
	if len(scope.Skipped) > 0 || err != nil {
		scope.Unlisted = true
	}
	if err != nil {
		return err, nil, nil
	}

	previews := r.startPreviews(ctx, config, scope)
	defer previews.stop()
	if err := r.readContent(ctx, config, scope, r.mediaSource(config, session), previews.settled); err != nil {
		previews.stop()
		return err, nil, nil
	}
	if err := previews.release(ctx, scope); err != nil {
		return nil, nil, err
	}
	if err := r.compareMedia(context.WithoutCancel(ctx), config, scope); err != nil {
		return nil, nil, err
	}
	if !previews.enabled() {
		return nil, nil, nil
	}
	// A Media Scan's comparison recounts its result while Preview may still record a failure;
	// counting again once Preview has finished keeps every one.
	previewErr = previews.finish(ctx, config, scope)
	return nil, errors.Join(previewErr, r.recountResults(context.WithoutCancel(ctx))), nil
}

// previewRun is the Preview that overlaps a scope's content read. It never stops the read: its own
// failure fails the scope only after the read and the comparison finish. A disabled Preview has no
// settled rows and nothing to wait for.
type previewRun struct {
	runner  *runner
	settled *settledRows
	wait    func() error
	stop    func()
}

// startPreviews starts the scope's Preview when the Job asks for it. A failed read stops Preview
// before the comparison, and cancellation stops it before the scope returns.
func (r *runner) startPreviews(ctx context.Context, config *Config, scope *Scope) *previewRun {
	previews := &previewRun{runner: r, wait: func() error { return nil }, stop: func() {}}
	if !previewEnabled(config.Spec.PreviewPolicy) {
		return previews
	}
	previews.settled = newSettledRows()
	previewCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- r.generatePreviews(previewCtx, config, scope, previews.settled) }()
	var once sync.Once
	var previewErr error
	previews.wait = func() error {
		once.Do(func() { previewErr = <-done; cancel() })
		return previewErr
	}
	previews.stop = func() { cancel(); _ = previews.wait() }
	return previews
}

func (p *previewRun) enabled() bool { return p.settled != nil }

// release lets Preview follow every row the read left, up to the last one before the comparison
// starts. The comparison adds rows of its own, which Preview never sees, so the entries Preview
// counts as skipped do not depend on how far it got when the comparison wrote them.
func (p *previewRun) release(ctx context.Context, scope *Scope) error {
	if !p.enabled() {
		return nil
	}
	// Like the comparison it precedes, the bound survives the operator's stop.
	var last sql.NullInt64
	if err := p.runner.scopeQuery(context.WithoutCancel(ctx), scope).Model(&Entry{}).Select("MAX(id)").Scan(&last).Error; err != nil {
		return err
	}
	p.settled.finish(last.Int64)
	return nil
}

// finish reports Preview once it is the only remaining work, after every content fact is known and
// its remaining generation workload can be classified, and waits for it.
func (p *previewRun) finish(ctx context.Context, config *Config, scope *Scope) error {
	if !p.enabled() {
		return nil
	}
	p.runner.setPhase(entity.JobPhase_JOB_PHASE_GENERATING_PREVIEWS)
	err := p.runner.classifyPreviews(ctx, config, scope)
	return errors.Join(p.wait(), err)
}

// keepsIncompleteRead reports a Media read that stopped partway, whose result a Media Scan applies:
// an operator's stop or server shutdown, a lost or unavailable device or Session, an I/O error that
// ended the listing or the read, or the read failure limit. Any other error fails the Scan with
// nothing applied.
func keepsIncompleteRead(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || mediapkg.IsReadUnavailable(err) || mediapkg.IsReadIOError(err) ||
		errors.Is(err, mediapkg.ErrReadFailureLimit)
}

// readsContent reports whether the Job reads content; under KNOWN_ONLY it takes what it already knows.
func readsContent(config *Config) bool {
	return config.Spec.SignaturePolicy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY
}

// walkInventory is the read core's enumeration. It records every file the Media lists, with its
// metadata, stored size, storage and source path, or that file's own read failure, and knows no
// Job kind or Library record: an observation enters the manifest unclassified until the Job compares
// it after the read. choose is the Job's step that decides, per observation, what the content read
// must still learn. With readContent the listing of packed files also reads their content.
//
// An I/O error on one file, directory or child is that item's own failure: a file gets its finding
// and a directory is skipped with its subtree, or a child that cannot be inspected is skipped, which
// the skipped entries report. The listing stops after ReadFailureLimit such failures in a row, or on
// any error that shows the device is gone or is not an I/O error.
func (r *runner) walkInventory(
	ctx context.Context, session mediapkg.ReadSession, readContent bool, choose func(row *Entry, file *mediapkg.InventoryEntry) error,
) (skipped []SkippedEntry, _ error) {
	var failures mediapkg.ReadFailures
	var stoppedAtSkipped bool

	// Rows are recorded together, since each commit takes its time, but no less than once a second, so that
	// the progress moves on through large files. Whatever ends the listing, the rows it has are recorded.
	var rows []*Entry
	flushed := time.Now()
	flush := func() error {
		if len(rows) == 0 {
			return nil
		}
		if err := r.db.WithContext(context.WithoutCancel(ctx)).CreateInBatches(rows, batchSize).Error; err != nil {
			return err
		}
		counts := executor.Counts{Files: int64(len(rows))}
		for _, row := range rows {
			counts.Bytes += row.ObservedSize
		}
		r.advanceCounts(counts)
		r.advanceResults(addedResults(rows))
		rows, flushed = nil, time.Now()
		return nil
	}
	var content func(read int)
	if readContent {
		content = r.readListed
	}
	err := session.WalkInventory(ctx, content, func(file *mediapkg.InventoryEntry) error {
		// An entry the listing could not read is skipped, and the entry that stops the listing is
		// skipped too, so the result knows where the listing ended.
		if file.Err != nil && file.Info == nil {
			skipped = append(skipped, SkippedEntry{Path: skippedPath(file), Reason: usertext.Describe(file.Err)})
			err := r.skipUnreadable(&failures, file)
			stoppedAtSkipped = err != nil
			return err
		}

		// A file whose facts cannot be represented keeps the size it has and fails on its own.
		facts, err := executor.InspectLocationFacts(file.Info)
		if err != nil {
			facts = &entity.LocationFileFacts{SizeBytes: file.Info.Size(), Mode: uint32(file.Info.Mode())}
		}
		row := &Entry{Path: file.Path, MatchedFinding: entity.ScanFinding_SCAN_FINDING_NOT_CHECKED,
			ObservedSize: facts.SizeBytes, ObservedStoredSize: file.StoredSize, ObservedOrder: append([]byte{}, file.Storage.GetOrder()...),
			ObservedDetail: &entity.ScanObservedDetail{Mode: facts.Mode, MtimeNs: facts.MtimeNs, Storage: file.Storage.GetMetadata()}}
		if err == nil {
			err = file.Err
		}
		if err == nil {
			err = r.resolveListed(session, row, file, choose)
		}
		if err == nil && file.SHA256 != nil {
			r.logInfo("Scan content file finished", logrus.Fields{"path": row.Path, "location_id": row.LocationID, "bytes": row.ObservedSize})
		}

		// A failure of this file alone is its finding; the comparison classifies it as unreadable.
		if err != nil {
			if err := r.recordMediaFailure(row, err); err != nil {
				return err
			}
		}
		if rows = append(rows, row); len(rows) == batchSize || time.Since(flushed) >= time.Second {
			if err := flush(); err != nil {
				return err
			}
		}

		// The file that reaches the limit keeps its own finding; the limit then stops the listing.
		return failures.Next(err)
	})
	err = errors.Join(err, flush())

	// A stop that left no skipped row of its own, at a file that has its row or inside the Backend's
	// walker, is carried by the listing root, so every stop makes the result incomplete.
	if err != nil && !stoppedAtSkipped {
		skipped = append(skipped, SkippedEntry{Path: ".", Reason: usertext.Describe(err)})
	}
	return skipped, err
}

// recordMediaFailure is a Media listing's rule for one file's failure: a device that is gone stops
// the listing, and any other failure is the file's own.
func (r *runner) recordMediaFailure(row *Entry, cause error) error {
	if stop := deviceGone(cause); stop != nil {
		r.logFileFailure(row, cause)
		return stop
	}
	return r.recordFileFailure(row, cause)
}

// resolveListed binds one listed file to its source and applies the Job's choice of what its content
// read must still learn.
func (r *runner) resolveListed(
	session mediapkg.ReadSession, row *Entry, file *mediapkg.InventoryEntry, choose func(row *Entry, file *mediapkg.InventoryEntry) error,
) error {
	source, err := session.Source(mediapkg.ReadRequest{Path: file.Path, Storage: file.Storage, StoredSize: file.StoredSize})
	if err == nil {
		err = source.Validate()
	}
	if err != nil {
		return err
	}
	row.observed().SourcePath = source.Path
	return choose(row, file)
}

// skipUnreadable decides what a failed entry does to the listing. An I/O error that does not show the
// device is gone is the entry's own failure: it is logged and counts toward the limit, and the listing
// goes on without it. Any other error stops the listing, as does the failure that reaches the limit.
func (r *runner) skipUnreadable(failures *mediapkg.ReadFailures, file *mediapkg.InventoryEntry) error {
	if !mediapkg.IsReadIOError(file.Err) || mediapkg.IsReadUnavailable(file.Err) {
		return file.Err
	}
	// The root has no relative path; its error names the opened path.
	path := file.Path
	var pathErr *fs.PathError
	if path == "" && errors.As(file.Err, &pathErr) {
		path = pathErr.Path
	}
	r.logResult("Scan listing skipped an entry it could not read", time.Time{}, file.Err, logrus.Fields{"path": path})
	return failures.Next(file.Err)
}

// skippedPath is the manifest path of a skipped entry; the Media's root has the empty listing path.
func skippedPath(file *mediapkg.InventoryEntry) string {
	if file.Path == "" {
		return "."
	}
	return file.Path
}

// chooseMediaRead is a Media Scan's step between observing an entry and reading its content, and
// it reads no Library record. Content that the listing read is recorded here, which leaves the content
// read nothing of that file. Media without a signature cache are read completely; on Media with one, a
// valid cache entry is reused unless the user asked to read everything. KNOWN_ONLY reads no content, also
// where the copies of a Volume carry no entry, as a Media series member's.
func chooseMediaRead(config *Config, session mediapkg.ReadSession) func(row *Entry, file *mediapkg.InventoryEntry) error {
	policy := config.Spec.SignaturePolicy
	cache := session.Capabilities().SignatureCache
	return func(row *Entry, file *mediapkg.InventoryEntry) error {
		if file.SHA256 != nil {
			recordHash(row, file.SHA256)
			row.ObservedDetail.CheckedAtNs = time.Now().UnixNano()
			return nil
		}
		row.ObservedUnread = readsContent(config)
		if !cache || policy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ {
			return nil
		}
		if row.ObservedDetail.GetSourcePath() == "" {
			return nil
		}
		// A compressed copy's plain entry describes its stored bytes; the decoding read reuses its
		// decoded hash instead.
		// KNOWN_ONLY records no stored signature: it persists only what it had before.
		if row.ObservedStoredSize != nil {
			if policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY {
				recordMarkedStored(row, file.Signature)
			}
			return nil
		}
		cached, valid, err := cachedSignature(file.Signature)
		if err != nil {
			return err
		}
		if describesRow(row, cached, valid) {
			recordHash(row, cached.SHA256[:])
		}
		return nil
	}
}

// recordMarkedStored records on a compressed copy's row the signature of its stored bytes when a
// fresh marker holds it: the marker's top-level hash is the stored bytes' hash written with
// the copy. A read that decodes the copy hashes the stored bytes itself and replaces it.
func recordMarkedStored(row *Entry, read mediapkg.SignatureRead) {
	marker := read.Entry
	if row.ObservedDetail.GetStorage().GetCompression() == "" || read.Err != nil || read.Status != signature.Fresh ||
		len(marker.SHA256) != sha256.Size || marker.Decoded == nil || marker.Size != *row.ObservedStoredSize {
		return
	}
	stored, err := entity.NewFileSignature(marker.SHA256, marker.Size)
	if err != nil {
		return
	}
	storage := proto.Clone(row.ObservedDetail.GetStorage()).(*entity.StorageMetadata)
	storage.StoredSignature = stored
	row.ObservedDetail.Storage = storage
}

// describesRow reports whether a fresh cached signature states the content the row observed: its
// size and mtime equal the row's.
func describesRow(row *Entry, cached signature.Entry, valid bool) bool {
	return valid && cached.Size == row.ObservedSize && cached.MtimeNS == row.ObservedDetail.GetMtimeNs()
}

// recordHash records one content observation as the signature that content states.
// Keeping a prior signature for equal content is the Job's comparison after the read.
func recordHash(entry *Entry, hash []byte) {
	entry.ObservedUnread = false
	entry.ObservedSignature, _ = entity.NewFileSignature(hash, entry.ObservedSize)
}

// scopeQuery selects the entries of a scope. The unary plus keeps SQLite from paging through the
// (location_id, path) index, which would read and sort the whole scope again for every page in ID order.
func (r *runner) scopeQuery(ctx context.Context, scope *Scope) *gorm.DB {
	return r.db.WithContext(ctx).Where("+location_id = ?", scope.LocationID)
}

func (r *runner) eachEntry(ctx context.Context, scope *Scope, use func(*Entry) error) error {
	// All post-enumeration stages consume bounded manifest pages, never a filesystem-sized slice.
	var after int64
	for {
		var rows []*Entry
		if err := r.scopeQuery(ctx, scope).Where("id > ?", after).Order("id").Limit(batchSize).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if err := use(row); err != nil {
				return err
			}
		}
		after = rows[len(rows)-1].ID
	}
}

// settledRows reports how far, in manifest ID order, this attempt has saved the content facts of
// the rows its content stage reads, so Preview can follow the read instead of waiting for all of
// it. Every row at or below the bound is either one the stage does not read or one whose result
// is saved. Only a stage that submits rows in ID order advances the bound; any other order leaves
// it until finish. A nil value is already finished.
type settledRows struct {
	lock    sync.Mutex
	changed chan struct{}
	pending []int64 // submitted IDs, ascending, front still unsaved
	saved   map[int64]bool
	last    int64
	bound   int64
	final   bool
}

func newSettledRows() *settledRows {
	return &settledRows{changed: make(chan struct{}), saved: make(map[int64]bool)}
}

// submit records rows handed to the read in ascending ID order.
func (s *settledRows) submit(ids []int64) {
	if s == nil || len(ids) == 0 {
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.pending = append(s.pending, ids...)
	s.last = ids[len(ids)-1]
	s.advance()
}

// save records rows whose results the stage persisted.
func (s *settledRows) save(ids []int64) {
	if s == nil || len(ids) == 0 {
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	for _, id := range ids {
		s.saved[id] = true
	}
	s.advance()
}

// advance moves the bound past the saved prefix of the submitted order; the caller holds the lock.
func (s *settledRows) advance() {
	for len(s.pending) > 0 && s.saved[s.pending[0]] {
		delete(s.saved, s.pending[0])
		s.pending = s.pending[1:]
	}
	bound := s.last
	if len(s.pending) > 0 {
		bound = s.pending[0] - 1
	}
	if bound > s.bound {
		s.bound = bound
		close(s.changed)
		s.changed = make(chan struct{})
	}
}

// finish releases every remaining row up to last, the final ID the scope has, once the content
// stage has returned.
func (s *settledRows) finish(last int64) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if !s.final {
		s.final, s.bound = true, max(s.bound, last)
		close(s.changed)
	}
}

// wait returns once the bound exceeds after or the stage finished.
func (s *settledRows) wait(ctx context.Context, after int64) (int64, bool, error) {
	for {
		s.lock.Lock()
		bound, final, changed := s.bound, s.final, s.changed
		s.lock.Unlock()
		if final || bound > after {
			return bound, final, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		}
	}
}

// previewConcurrency bounds active Preview file callbacks. The Preview manager applies live
// capacity at each file slot; this traversal only sets a bounded upstream ceiling.
const previewConcurrency = 16

func (r *runner) eachPreviewEntry(ctx context.Context, scope *Scope, settled *settledRows, use func(context.Context, *Entry) error) error {
	// Keep at most one bounded manifest page and a fixed number of active file callbacks in memory.
	// The bound rolls over pages, so one slow file holds only its own slot.
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(previewConcurrency)
	feed := func() error {
		var after int64
		for {
			bound, final, err := settled.wait(work, after)
			if err != nil {
				return err
			}
			var rows []*Entry
			if err := r.scopeQuery(work, scope).Where("id > ? AND id <= ?", after, bound).Order("id").Limit(batchSize).Find(&rows).Error; err != nil {
				return err
			}
			if len(rows) == 0 {
				if final {
					return nil
				}
				after = bound
				continue
			}
			for _, row := range rows {
				if err := work.Err(); err != nil {
					return err
				}
				group.Go(func() error { return use(work, row) })
			}
			after = rows[len(rows)-1].ID
		}
	}
	feedErr := feed()
	if err := group.Wait(); err != nil {
		return err
	}
	if feedErr != nil {
		return feedErr
	}
	return ctx.Err()
}

// classifyPreviews classifies the scope's remaining unique generation workload once every content
// fact is known, and opens the Preview stage window. Generations this attempt already settled are
// part of its samples, not of the remaining workload.
func (r *runner) classifyPreviews(ctx context.Context, config *Config, scope *Scope) error {
	remaining, err := r.previewWorkload(ctx, config, scope)
	if err != nil {
		return err
	}
	r.lock.Lock()
	defer r.lock.Unlock()
	if !r.previewTiming.workKnown {
		r.previewTiming.workTotal, r.previewTiming.workKnown = r.previewTiming.samples+remaining, true
	}
	r.samplePreview()
	return nil
}

func (r *runner) generatePreviews(ctx context.Context, config *Config, scope *Scope, settled *settledRows) (returnErr error) {
	// Every exit clears the scope's timing, so a classification made meanwhile is never discarded.
	r.lock.Lock()
	r.contentScope = scope
	r.lock.Unlock()
	started := time.Now()
	var generated, reused, skipped, failed atomic.Int64
	defer func() {
		r.lock.Lock()
		// Outcomes accumulate over the attempt's scopes and outlive the phase, the way its speed
		// does; nothing about a successful Preview is stored per entry.
		r.previewOutcomes.ready += reused.Load() + generated.Load()
		r.previewOutcomes.skipped += skipped.Load()
		r.previewOutcomes.failed += failed.Load()
		r.previewTiming = previewTiming{}
		r.contentScope = nil
		r.lock.Unlock()
		r.logResult("Scan Preview scope finished", started, returnErr, logrus.Fields{
			"location_id": scope.LocationID, "path": scope.Path, "generated": generated.Load(),
			"reused": reused.Load(), "skipped": skipped.Load(), "failed": failed.Load(),
		})
	}()

	// Traverse bounded pages, allowing skips and reused assets to inform the observed workload mix.
	return r.eachPreviewEntry(ctx, scope, settled, func(ctx context.Context, row *Entry) error {
		// Only observed, supported content with usable facts can produce derivative assets.
		if row.MatchedChange == entity.ScanChange_SCAN_CHANGE_REMOVED {
			return nil
		}
		defer func() {
			r.lock.Lock()
			r.previewTiming.completed++
			r.samplePreview()
			r.lock.Unlock()
		}()
		// Nothing to do is not an outcome: a skipped entry stays empty and is reported as skipped.
		if !r.previewEligible(config, row) {
			skipped.Add(1)
			return nil
		}
		// The content store answers whether this content already has assets. Nothing about that
		// answer is stored per entry: the bundle's presence is the fact, and a Job keeps only the
		// files whose Preview could not be produced.
		signature := row.ObservedSignature
		if config.Spec.PreviewPolicy != entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL {
			exists, err := r.exe.Previews().Exists(signature)
			if err != nil {
				return err
			}
			if exists {
				reused.Add(1)
				return r.clearPreviewFailure(ctx, row)
			}
		}
		// Assets are content-addressed, so duplicate entries share the same attempt result.
		generation, owner := r.beginPreviewGeneration(signature)
		if !owner {
			select {
			case <-generation.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			if generation.err == nil {
				reused.Add(1)
				return r.clearPreviewFailure(ctx, row)
			}
			failed.Add(1)
			return r.recordPreviewFailure(ctx, row, usertext.Describe(generation.err))
		}
		{
			// A missing bundle is generated. Reuse never reaches here, so no decoder time is spent
			// on content that already has assets.
			force := config.Spec.PreviewPolicy == entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL

			// Bracket the actual manager call so metadata traversal never becomes decoder time.
			started := time.Now()
			fields := logrus.Fields{"path": row.Path, "location_id": row.LocationID}
			r.logInfo("Scan Preview started", fields)
			// Progress events stay counters rather than log lines; only the decoder start is a work sample.
			var actualGeneration atomic.Bool
			progressCtx := previewpkg.WithProgress(ctx, func(event previewprotocol.Event) {
				if event.Phase == "generate" {
					actualGeneration.Store(true)
				}
			})
			_, err := r.exe.Previews().Generate(
				progressCtx, row.ObservedDetail.GetSourcePath(), signatureHash(signature), row.ObservedSize, row.ObservedDetail.GetMtimeNs(), force, config.PreviewJobSettings,
			)
			r.finishPreviewGeneration(generation, err)
			if actualGeneration.Load() || err != nil {
				r.lock.Lock()
				if actualGeneration.Load() {
					r.previewTiming.samples++
				} else {
					// Pre-decoder failures have no remaining generation work and cannot provide a
					// rate sample; a disabled generator makes the whole workload unknown.
					r.previewTiming.workTotal = max(r.previewTiming.samples, r.previewTiming.workTotal-1)
				}
				if errors.Is(err, previewpkg.ErrDisabled) {
					// A runtime-disabled generator has no remaining workload to estimate.
					r.previewTiming.workTotal, r.previewTiming.workKnown = 0, true
				}
				r.lock.Unlock()
			}
			r.logResult("Scan Preview finished", started, err, fields)

			// Generator failure remains a per-item finding.
			if err != nil {
				failed.Add(1)
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return r.recordPreviewFailure(ctx, row, usertext.Describe(err))
			}
			generated.Add(1)
		}
		return r.clearPreviewFailure(ctx, row)
	})
}

// recordPreviewFailure is the phase's only per-entry write: the bundle a Preview needs could not
// be produced, and this is why. Everything else about a Preview is the content store's answer.
// It writes only its own column, because comparison may update the same row concurrently.
func (r *runner) recordPreviewFailure(ctx context.Context, row *Entry, message string) error {
	var results resultCounts
	if row.PreviewError != "" {
		results.previewFailures--
	}
	row.PreviewError = message
	if err := r.db.WithContext(ctx).Model(row).Update("preview_error", message).Error; err != nil {
		return err
	}
	if message != "" {
		results.previewFailures++
	}
	r.advanceResults(results)
	return nil
}

// clearPreviewFailure drops a reason a previous attempt recorded for the same entry.
func (r *runner) clearPreviewFailure(ctx context.Context, row *Entry) error {
	if row.PreviewError == "" {
		return nil
	}
	return r.recordPreviewFailure(ctx, row, "")
}
