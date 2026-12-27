package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
)

// readBackItem is one staged file as a hash-only transfer item. Its result is compared with what the
// transfer wrote.
type readBackItem struct {
	*mediapkg.BoundSource
	row *Item
	// stored hashes the stored bytes of a compressed copy as the engine decodes them.
	stored mediapkg.StoredHash
}

func (i *readBackItem) Targets() []string { return nil }

// confirmed reports whether a read that returned no error is what the transfer wrote. A copy
// stored as is must have the transferred size and SHA-256. A compressed copy is decoded, and the
// decoded content must have them too; the stored bytes must also have the signature recorded when
// the copy was written, so damage to the stored bytes that the decoder tolerates still fails.
func (i *readBackItem) confirmed(result transfer.Result) bool {
	expected := i.row.Result
	if result.Size != expected.GetSizeBytes() || !bytes.Equal(result.SHA256, resultHash(expected)) {
		return false
	}
	if expected.GetStorage().GetCompression() == "" {
		return true
	}
	recorded := expected.GetStorage().GetStoredSignature()
	return len(recorded) == 0 || bytes.Equal(i.stored.Signature(), recorded)
}

// readBack reads the staged files of one written Media back through its read Session, as the
// results callback of one engine run.
type readBack struct {
	runner     *jobArchiveRunner
	session    mediapkg.ReadSession
	ctx        context.Context
	cleanupCtx context.Context
	pageSize   int
	failures   mediapkg.ReadFailures

	// hardStopped closes when the engine ends the run without per-item accounting; set before the run.
	hardStopped <-chan struct{}

	// The feed alone changes these. queried is the last Media path queried and rows the queried
	// files not yet resolved. last is the last Media path of the page returned. unresolved is a
	// file whose source failed, which takes its place in read order once the engine holds the files
	// before it.
	queried    string
	rows       []*Item
	last       string
	unresolved *resolveFailure

	// lock guards the fields below, which the feed and the results callback both change.
	lock sync.Mutex
	// cursor is the last Media path of the pages the engine accepted: the files after it were never
	// handed to the engine.
	cursor string
	// stop is why the read-back ended before its last file: a lost device, the read failure limit
	// or cancellation. failure is a failed database operation.
	stop, failure error
	// unconfirmed counts the files returned to pending; unread is the part of them never read.
	unconfirmed, unread int
}

// readBackStaged reads every staged file back through the written Media's read Session and keeps
// only those whose size and SHA-256 match the transferred content; the others return to pending.
// Read failures follow the rules of every read: a failure that shows the device is gone, the I/O
// failure limit or cancellation stops the read-back and returns the unread files as well. A failed
// Finalize returns every staged file, because the files read may not have come from this Media. The
// returned time is when the kept files were checked; it is zero when none were.
func (a *jobArchiveRunner) readBackStaged(
	ctx, cleanupCtx context.Context, session mediapkg.ReadSession,
) (time.Time, error) {
	r := &readBack{runner: a, session: session, ctx: ctx, cleanupCtx: cleanupCtx}
	runErr := r.run()
	if r.failure == nil {
		if r.stop == nil {
			r.stop = runErr
		}
		r.failure = r.resetUnread()
	}
	if r.unread > 0 {
		a.logger.WithContext(cleanupCtx).
			Warnf("read-back stopped, %d written files were not read and return to pending", r.unread)
	}

	_, finalizeErr := session.Finalize(cleanupCtx, r.stop)
	if r.failure != nil || finalizeErr != nil {
		return time.Time{}, errors.Join(r.failure, finalizeErr, a.resetStagedItems(cleanupCtx))
	}
	checked := time.Now()
	if r.unconfirmed > 0 {
		return checked, errors.Join(
			r.stop, usertext.With(fmt.Errorf("read-back did not confirm %d written files; they stay pending", r.unconfirmed), "YATM could not confirm %d files after the write. These files stay pending. Archive them to another Media.", r.unconfirmed),
		)
	}
	return checked, r.stop
}

func (r *readBack) run() error {
	settings, err := executor.JobExecutionSettings(r.ctx)
	if err != nil {
		return err
	}
	r.pageSize = min(int(settings.GetReadBatch()), batchSize)
	// Every read-back file is read in full: a cached hash would not show what the Media holds.
	options := []transfer.Option{
		transfer.WithHashPolicy(transfer.HashRead),
		transfer.SetFromDevice(mediapkg.DeviceOptions(r.session.Capabilities().Read)...),
		transfer.WithLogger(r.runner.logger),
	}
	engine, err := transfer.NewStream(r.ctx, r.onResults, append(options, r.runner.exe.TransferOptions(settings, executor.SessionBuffers(settings, r.session.Capabilities()))...)...)
	if err != nil {
		return err
	}
	r.hardStopped = engine.HardStopped()
	return mediapkg.RunCopyPages(r.ctx, engine, &r.failures, r.nextPage)
}

// resolveFailure is a file whose source the Session could not resolve.
type resolveFailure struct {
	row *Item
	err error
}

// nextPage returns the next staged files in Media path order, or io.EOF once the read-back is
// complete or stopped. A file whose source cannot be resolved is read like any other that fails:
// it counts in read order and a lost device stops the read-back.
func (r *readBack) nextPage(ctx context.Context) ([]transfer.Item, error) {
	// The engine called for this page only after it accepted the previous one.
	r.lock.Lock()
	r.cursor = r.last
	r.lock.Unlock()

	for {
		if err := ctx.Err(); err != nil {
			r.record(err, nil)
		}
		if r.halted() {
			return nil, io.EOF
		}
		if r.unresolved != nil {
			r.settleUnresolved()
			continue
		}
		if len(r.rows) == 0 {
			if err := r.queryRows(); err != nil {
				return nil, err
			}
			if len(r.rows) == 0 {
				return nil, io.EOF
			}
		}
		if items := r.resolveRows(); len(items) > 0 {
			return items, nil
		}
	}
}

func (r *readBack) halted() bool {
	r.lock.Lock()
	defer r.lock.Unlock()
	return r.stop != nil || r.failure != nil
}

func (r *readBack) queryRows() error {
	err := r.runner.db.WithContext(r.cleanupCtx).
		Where("status = ? AND media_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, r.queried).
		Order("media_path").Limit(r.pageSize).Find(&r.rows).Error
	if err != nil {
		err = fmt.Errorf("query staged Archive items for read-back failed, cursor=%q, %w", r.queried, err)
		r.record(nil, err)
		return err
	}
	if len(r.rows) > 0 {
		r.queried = r.rows[len(r.rows)-1].MediaPath
	}
	return nil
}

// resolveRows turns the queried files into items up to the first file whose source fails, which
// it leaves in unresolved.
func (r *readBack) resolveRows() []transfer.Item {
	var items []transfer.Item
	for len(r.rows) > 0 {
		row := r.rows[0]
		r.rows = r.rows[1:]
		ref, err := r.session.Source(mediapkg.ReadRequest{
			Path: row.MediaPath, Storage: storagePosition(row.Result.GetStorage()), StoredSize: row.Result.StoredSizeBytes,
		})
		if err == nil {
			err = ref.Validate()
		}
		if err != nil {
			r.unresolved = &resolveFailure{row: row, err: err}
			break
		}

		item := &readBackItem{row: row}
		item.BoundSource = mediapkg.NewBoundSource(
			row.MediaPath, ref, row.Result.GetStorage(), row.Result.GetSizeBytes(), &item.stored,
		)
		items = append(items, item)
		r.last = row.MediaPath
	}
	return items
}

// settleUnresolved gives the file whose source failed its place in read order and applies the read
// rules to it.
func (r *readBack) settleUnresolved() {
	failure := r.unresolved
	r.unresolved = nil
	item := &readBackItem{row: failure.row}
	r.failures.Issue([]transfer.Item{item})
	r.unconfirm(failure.row, failure.err, r.observe(item, failure.err))
}

// observe records the read outcome of one file and returns the stop it shows: the read failure
// limit, a lost device or cancellation.
func (r *readBack) observe(job transfer.Item, err error) error {
	stop := r.failures.Observe(job, err)
	if stop == nil && err != nil && (mediapkg.IsReadUnavailable(err) || r.ctx.Err() != nil) {
		stop = errors.Join(err, r.ctx.Err())
	}
	return stop
}

// onResults settles one batch of results: a file whose read matches the transferred content stays
// staged, every other file returns to pending. A decode failure shows damage, not a failed device,
// so it neither counts toward nor resets the read failure run; a size or SHA-256 that differs was
// delivered by the device, so it resets the run. A file the engine accepted but never started carries the
// stop that ended the read-back: it returns to pending without a warning of its own.
func (r *readBack) onResults(results []transfer.Result) error {
	for _, result := range results {
		item, ok := result.Job.(*readBackItem)
		if !ok {
			return errors.New("read-back result carries an unknown item")
		}
		unopened := item.Unopened()
		if unopened {
			// A stop cause delivered to an unopened endpoint cannot observe that file.
			result.Err = errors.Join(mediapkg.ErrReadUnavailable, result.Err)
		}
		swept := unopened || r.endedBy(result.Err)
		// The file that reaches the limit keeps its own outcome; the limit then stops the read-back.
		stop := r.observe(result.Job, result.Err)
		if result.Err == nil && item.confirmed(result) {
			r.record(stop, nil)
			continue
		}
		if swept {
			r.release(item.row, stop, true)
			continue
		}

		reason := result.Err
		if reason == nil {
			reason = errors.New("size or SHA-256 differs from the transferred content")
		}
		r.unconfirm(item.row, reason, stop)
	}

	r.lock.Lock()
	defer r.lock.Unlock()
	return errors.Join(r.stop, r.failure)
}

// unconfirm returns one file to pending with the reason, and records the stop it showed.
func (r *readBack) unconfirm(row *Item, reason, stop error) {
	r.runner.logger.WithContext(r.cleanupCtx).WithError(reason).
		Warnf("read-back did not confirm the written file, path=%q", row.MediaPath)
	r.release(row, stop, false)
}

// release returns one file to pending; unread marks a file that was never read.
func (r *readBack) release(row *Item, stop error, unread bool) {
	err := resetOneItem(r.runner.db.WithContext(r.cleanupCtx), row.ID)
	r.lock.Lock()
	defer r.lock.Unlock()
	if err == nil {
		r.unconfirmed++
		if unread {
			r.unread++
		}
	}
	r.recordLocked(stop, err)
}

// endedBy reports whether err is the stop that ended the read-back, as the engine hands it to a file it
// accepted but never started.
func (r *readBack) endedBy(err error) bool {
	if err == nil {
		return false
	}
	r.lock.Lock()
	stop := r.stop
	r.lock.Unlock()
	return stop != nil && (errors.Is(err, stop) || errors.Is(err, r.ctx.Err()))
}

func (r *readBack) record(stop, failure error) {
	r.lock.Lock()
	defer r.lock.Unlock()
	r.recordLocked(stop, failure)
}

// recordLocked keeps the first stop cause and the first failure.
func (r *readBack) recordLocked(stop, failure error) {
	if r.stop == nil {
		r.stop = stop
	}
	if r.failure == nil {
		r.failure = failure
	}
}

// resetUnread returns the staged files that were not confirmed because the read-back ended early
// to pending: the files after the last accepted page. After a hard stop of the engine the results of
// accepted files may be lost, so it returns an error and every staged file returns to pending.
func (r *readBack) resetUnread() error {
	select {
	case <-r.hardStopped:
		return errors.New("read-back ended in a hard stop of the transfer engine and lost the results of accepted files")
	default:
	}
	r.lock.Lock()
	cursor := r.cursor
	r.lock.Unlock()

	if r.stop == nil {
		return nil
	}
	updated := r.runner.db.WithContext(r.cleanupCtx).Model(&Item{}).
		Where("status = ? AND media_path > ?", entity.CopyStatus_COPY_STATUS_STAGED, cursor).
		Updates(map[string]any{
			"status": entity.CopyStatus_COPY_STATUS_PENDING, "media_path": "", "media_id": nil, "result": nil,
		})
	if updated.Error != nil {
		return fmt.Errorf("reset unread Archive items failed, cursor=%q, %w", cursor, updated.Error)
	}
	r.unconfirmed += int(updated.RowsAffected)
	r.unread += int(updated.RowsAffected)
	return nil
}

// resultHash is the SHA-256 the verifying read of a copy returned; nil when its signature is invalid.
func resultHash(result *entity.ArchiveCopyResult) []byte {
	hash, _ := entity.SignatureSHA256(result.GetSignature())
	return hash
}
