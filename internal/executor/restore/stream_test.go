package restore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupVolumeRestore publishes one Volume holding the given files and freezes one Restore
// Job over every saved version of them.
func setupVolumeRestore(t *testing.T, name string, files map[string][]byte) (*jobRestoreRunner, *entity.ReadMediaTarget, []*copyCandidate) {
	t.Helper()
	return setupVolumeRestoreMode(t, name, files, 0o644)
}

// setupVolumeRestoreMode is setupVolumeRestore with saved versions of the given mode; arrange prepares each file
// on the Volume.
func setupVolumeRestoreMode(
	t *testing.T, name string, files map[string][]byte, mode fs.FileMode, arrange ...func(filename string),
) (*jobRestoreRunner, *entity.ReadMediaTarget, []*copyCandidate) {
	t.Helper()
	ctx := context.Background()
	exe, lib := setupTestExecutor(t)
	_, identity, volumeRoot := volumesOf(exe).Add(t, name, false)

	// Publish every source file into the Library under this Volume.
	media := &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: name,
		Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano()}
	fileIDs := make([]int64, 0, len(files))
	for filename, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(volumeRoot, filename)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(volumeRoot, filename), content, 0o644))
		for _, prepare := range arrange {
			prepare(filepath.Join(volumeRoot, filename))
		}
		_, file := createMediaFileMode(t, lib, media, filename, content, nil, mode)
		fileIDs = append(fileIDs, file.ID)
	}
	job := createRestoreJob(t, exe, fileIDs...)
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)

	var copies []*Copy
	require.NoError(t, runner.db.Order("id").Find(&copies).Error)
	require.Len(t, copies, len(files))
	candidates, err := runner.copyCandidates(ctx, copies)
	require.NoError(t, err)
	return runner, readVolumeTarget(exe, identity), candidates
}

// completeCandidate reports one transfer result through the attempt's results callback, drains the
// writer, and returns the attempt's terminal error.
func completeCandidate(t *testing.T, runner *jobRestoreRunner, copy *copyCandidate, result transfer.Result) error {
	t.Helper()
	buffer := startTestBuffer(t, runner)
	item := nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy)
	result.Job = item
	if err := buffer.onResults([]transfer.Result{result}); err != nil {
		return err
	}
	return buffer.Close()
}

// startTestBuffer opens the result path of a Media attempt that is not running, with fixed
// execution settings, and drains its writer when the test ends.
func startTestBuffer(t *testing.T, runner *jobRestoreRunner) *copyBuffer {
	t.Helper()
	buffer, err := newCopyBuffer(context.Background(), runner)
	require.NoError(t, err)
	t.Cleanup(func() { _ = buffer.Close() })
	return buffer
}

// TestRestoreTargetFailureIsPerItemOutcome maps the engine's per-target outcome onto the Job: one
// failed target is no longer an item the engine could not process, so the candidate keeps its
// PENDING status, records the read outcome, and reports the target error with its identity.
func TestRestoreTargetFailureIsPerItemOutcome(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "partial", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]

	err := completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: transfer.ErrTargetNoSpace}}})
	require.ErrorIs(t, err, transfer.ErrTargetNoSpace)
	require.ErrorContains(t, err, "restore target failed")

	var stored Copy
	require.NoError(t, runner.db.First(&stored, copy.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, stored.Status)
	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.False(t, output.staged(), "a failed target stages no output")
}

func TestRestoreItemFailureDoesNotStopLaterResultBatches(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "independent", map[string][]byte{
		"first.txt": []byte("first"), "second.txt": []byte("second"),
	})
	buffer := startTestBuffer(t, runner)
	result := func(copy *copyCandidate, err error) transfer.Result {
		return transfer.Result{Job: nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy),
			Size: copy.Size, SHA256: signatureHash(copy.Signature),
			Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: err}}}
	}

	// Wait for the first failure to settle before delivering a later independent completion.
	require.NoError(t, buffer.onResults([]transfer.Result{result(copies[0], transfer.ErrTargetNoSpace)}))
	require.Eventually(t, func() bool {
		var output File
		return runner.db.First(&output, copies[0].ItemID).Error == nil && output.ResultDetail.GetMessage() != ""
	}, 5*time.Second, time.Millisecond)
	writeOutput(t, runner, copies[1], []byte("second"))
	require.NoError(t, buffer.onResults([]transfer.Result{result(copies[1], nil)}))
	require.ErrorIs(t, buffer.Close(), transfer.ErrTargetNoSpace)
	var output File
	require.NoError(t, runner.db.First(&output, copies[1].ItemID).Error)
	require.True(t, output.staged(), "a settled item failure must not reject later accepted results")
}

func TestRestoreStopsWhenADeviceIsLost(t *testing.T) {
	// A lost device stops the attempt after recording its item; the other copy stays pending.
	runner, _, copies := setupVolumeRestore(t, "lost", map[string][]byte{
		"first.txt": []byte("first"), "second.txt": []byte("second"),
	})
	buffer := startTestBuffer(t, runner)
	lost := &fs.PathError{Op: "read", Path: "first.txt", Err: syscall.ENODEV}
	copy := copies[0]
	err := buffer.onResults([]transfer.Result{{Job: nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: lost}}}})
	require.ErrorIs(t, err, syscall.ENODEV)
	require.ErrorIs(t, buffer.Close(), syscall.ENODEV)
	for _, copy := range copies {
		var stored Copy
		require.NoError(t, runner.db.First(&stored, copy.ID).Error)
		require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, stored.Status)
	}

	// An ordinary file failure is the file's own and does not stop the attempt.
	buffer = startTestBuffer(t, runner)
	require.NoError(t, buffer.onResults([]transfer.Result{{Job: nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: &fs.PathError{Op: "read", Path: "first.txt", Err: syscall.EIO}}}}}))
}

func TestRestoreStopsAfterConsecutiveSourceIOFailures(t *testing.T) {
	// Source I/O failures count in read order; the copy that reaches the limit stops the attempt,
	// while destination failures neither count nor stop.
	files := map[string][]byte{}
	for i := range mediapkg.ReadFailureLimit {
		files[fmt.Sprintf("file-%02d.txt", i)] = []byte(fmt.Sprintf("content %02d", i))
	}
	runner, _, copies := setupVolumeRestore(t, "consecutive", files)
	buffer := startTestBuffer(t, runner)
	sourceEIO := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	result := func(copy *copyCandidate, err error) transfer.Result {
		job := nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy)
		buffer.failures.Issue([]transfer.Item{job})
		return transfer.Result{Job: job, Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: err}}}
	}
	require.NoError(t, buffer.onResults([]transfer.Result{result(copies[0], &fs.PathError{Op: "write", Path: "out", Err: syscall.EIO})}),
		"a destination failure is not a read failure")
	for i, copy := range copies {
		err := buffer.onResults([]transfer.Result{result(copy, sourceEIO)})
		if i < len(copies)-1 {
			require.NoError(t, err, i)
			continue
		}
		require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	}
}

func TestRestoreReusedReadyOutputRetainsDamage(t *testing.T) {
	ctx := context.Background()
	runner, _, copies := setupVolumeRestore(t, "damaged-reuse", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]
	content := []byte("damaged output")
	hash := sha256.Sum256(content)
	require.NoError(t, os.MkdirAll(filepath.Dir(runner.restoreTarget(copy.TargetPath)), 0o755))
	require.NoError(t, os.WriteFile(runner.restoreTarget(copy.TargetPath), content, 0o644))
	signature, err := entity.NewFileSignature(hash[:], int64(len(content)))
	require.NoError(t, err)
	require.NoError(t, runner.stageOutput(ctx, copy, signature, int64(len(content)), true))

	// A later explicit Media attempt verifies and reuses these bytes without promoting them.
	require.NoError(t, runner.checkStaged(ctx, copy.MediaID))
	source := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: copy.MediaID, session: &testReadSession{root: "/media"}, batch: 1}
	item, err := source.resolve(ctx, pageOf(t, source, copy))
	require.NoError(t, err)
	require.Nil(t, item)
	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.True(t, output.staged())
	require.True(t, output.ResultDamaged)
	require.Equal(t, signature, output.ResultDetail.GetActualSignature())
}

// pageOf reads the candidate again as the next page would.
func pageOf(t *testing.T, source *copyItems, copy *copyCandidate) *copyCandidate {
	t.Helper()
	row := new(Copy)
	require.NoError(t, source.runner.db.First(row, copy.ID).Error)
	page, err := source.pageCandidates(t.Context(), []*Copy{row})
	require.NoError(t, err)
	return page[0]
}

// writeOutput stands in for the bytes the engine writes before it reports a completed target.
func writeOutput(t *testing.T, runner *jobRestoreRunner, copy *copyCandidate, content []byte) {
	t.Helper()
	target := runner.restoreTarget(copy.TargetPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
	require.NoError(t, os.WriteFile(target, content, 0o600))
}

// TestRestoreRetryTrustsUnchangedStagedOutput stages one output through the results path, then
// replaces its bytes with different content of the same size while keeping the applied mode and
// mtime. A retry that read the content would reject it; an unchanged output is trusted by Lstat,
// and changing its mtime brings back the content verification.
func TestRestoreRetryTrustsUnchangedStagedOutput(t *testing.T) {
	ctx := context.Background()
	runner, _, copies := setupVolumeRestore(t, "staged-reuse", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]
	writeOutput(t, runner, copy, []byte("saved"))
	require.NoError(t, completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath)}}}))

	// Staging applied the selected version's metadata to the complete bytes.
	target := runner.restoreTarget(copy.TargetPath)
	info, err := os.Lstat(target)
	require.NoError(t, err)
	require.Equal(t, copy.MtimeNS, info.ModTime().UnixNano())
	require.Equal(t, fs.FileMode(copy.Mode).Perm(), info.Mode().Perm())

	// Same size, mode and mtime: the retry settles the item without reading its bytes.
	require.NoError(t, os.WriteFile(target, []byte("other"), 0o600))
	modified := time.Unix(0, copy.MtimeNS)
	require.NoError(t, os.Chtimes(target, modified, modified))
	source := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: copy.MediaID, session: &testReadSession{root: "/media"}, batch: 1}
	retry := func() (bool, error) {
		require.NoError(t, runner.checkStaged(ctx, copy.MediaID))
		return source.reuseOutput(ctx, pageOf(t, source, copy))
	}
	reused, err := retry()
	require.NoError(t, err)
	require.True(t, reused)

	// A changed mtime is not trusted: content verification rejects the different bytes.
	changed := modified.Add(time.Second)
	require.NoError(t, os.Chtimes(target, changed, changed))
	_, err = retry()
	var local *restoreItemError
	require.ErrorAs(t, err, &local)
	require.ErrorContains(t, err, "reserved Restore output changed")

	// A changed size is not trusted either, while verified original bytes are still reused.
	require.NoError(t, os.WriteFile(target, []byte("longer"), 0o600))
	require.NoError(t, os.Chtimes(target, modified, modified))
	_, err = retry()
	require.ErrorContains(t, err, "reserved Restore output changed")
	require.NoError(t, os.WriteFile(target, []byte("saved"), 0o600))
	require.NoError(t, os.Chtimes(target, changed, changed))
	reused, err = retry()
	require.NoError(t, err)
	require.True(t, reused)
}

// TestRestoreEveryTargetFailedIsStillACompletion keeps the completion path reachable for an
// item that wrote nothing anywhere: the runner resolves it, reports it, and leaves the
// candidate pending for a later attempt.
func TestRestoreEveryTargetFailedIsStillACompletion(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "nowhere", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]

	err := completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: errors.New("destination is read-only")}}})
	require.ErrorContains(t, err, "destination is read-only")

	// A target error is never a damage finding: the source read is unverified, not unhealthy.
	var stored Copy
	require.NoError(t, runner.db.First(&stored, copy.ID).Error)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED, stored.HealthDetail.GetStatus())
}

// TestRestoreResultsArePersistedByTheSharedWriter proves the writer is the only persistence path:
// the callback only enqueues, and the drain records the staged facts it accepted.
func TestRestoreResultsArePersistedByTheSharedWriter(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "callback", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]

	var statements atomic.Int64
	count := func(*gorm.DB) { statements.Add(1) }
	require.NoError(t, runner.db.Callback().Query().Before("gorm:query").Register("test:callback-query-io", count))
	require.NoError(t, runner.db.Callback().Create().Before("gorm:create").Register("test:callback-create-io", count))
	t.Cleanup(func() {
		_ = runner.db.Callback().Query().Remove("test:callback-query-io")
		_ = runner.db.Callback().Create().Remove("test:callback-create-io")
	})

	writeOutput(t, runner, copy, []byte("saved"))
	err := completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath)}}})
	require.NoError(t, err)
	require.NotZero(t, statements.Load(), "the drain persists its own results")

	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.True(t, output.staged())
}

// TestRestoreWriterFailureStopsTheAttempt pins the mapping for a failed persistence: the error is
// reported by the writer, which stops the feed, and the candidate stays PENDING.
func TestRestoreWriterFailureStopsTheAttempt(t *testing.T) {
	// Prepare one pending copy shared by both failure cases.
	runner, _, copies := setupVolumeRestore(t, "failure", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]

	// A target-level failure is an item outcome, not a staged result.
	buffer := startTestBuffer(t, runner)
	item := nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy)
	require.NoError(t, buffer.onResults([]transfer.Result{{
		Job: item, Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath), Err: transfer.ErrTargetNoSpace}},
	}}))
	require.ErrorIs(t, buffer.Close(), transfer.ErrTargetNoSpace)
	var output File
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.False(t, output.staged())

	// A failed persistence is the runner's own failure and is reported the same way.
	persistErr := errors.New("job database is unavailable")
	require.NoError(t, runner.db.Callback().Update().Before("gorm:update").Register("test:restore-persist", func(tx *gorm.DB) {
		if tx.Statement.Table == "copies" {
			tx.AddError(persistErr)
		}
	}))
	t.Cleanup(func() { _ = runner.db.Callback().Update().Remove("test:restore-persist") })
	buffer = startTestBuffer(t, runner)

	// The asynchronous write may fail before the callback returns or after it hands over the batch.
	err := buffer.onResults([]transfer.Result{{
		Job: item, Size: copy.Size, SHA256: signatureHash(copy.Signature),
		Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath)}},
	}})
	require.True(t, err == nil || errors.Is(err, persistErr), "callback reported %v", err)

	// Once recorded, the persistence error stops the feed and survives the drain without staging output.
	require.Eventually(t, func() bool { return buffer.writer.Failure() != nil }, 5*time.Second, time.Millisecond)
	require.ErrorIs(t, buffer.onResults(nil), persistErr, "the recorded error stops the feed")
	require.ErrorIs(t, buffer.Close(), persistErr)
	var stored Copy
	require.NoError(t, runner.db.First(&stored, copy.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, stored.Status)
	require.NoError(t, runner.db.First(&output, copy.ItemID).Error)
	require.False(t, output.staged(), "a failed persistence stages nothing")
}

// TestRestorePagesGiveEveryCandidateOneItem proves one manifest page is one Submit: the pager
// hands over the batch it resolved and reports io.EOF when the manifest is exhausted.
func TestRestorePagesGiveEveryCandidateOneItem(t *testing.T) {
	ctx := context.Background()
	runner, _, copies := setupVolumeRestore(t, "handover", map[string][]byte{
		"first.txt": []byte("first"), "second.txt": []byte("second"),
	})

	// One candidate per batch forces one handover between the two items.
	session := &testReadSession{root: "/media", capabilities: mediapkg.Capabilities{Read: mediapkg.AccessConcurrentRandom}}
	source := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: copies[0].MediaID, session: session, batch: 1}

	items, err := source.nextPage(ctx)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.IsType(t, &copyJob{}, items[0])

	items, err = source.nextPage(ctx)
	require.NoError(t, err)
	require.Len(t, items, 1)

	items, err = source.nextPage(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, items)
}

// TestRestoreGracefulStopEndsFeedingWithoutAFailure keeps the operator's own cancellation out of
// the persistence path: the pager hands over no element once the attempt has stopped.
func TestRestoreGracefulStopEndsFeedingWithoutAFailure(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "cancel", map[string][]byte{
		"first.txt": []byte("first"), "second.txt": []byte("second"),
	})

	ctx, cancel := context.WithCancel(context.Background())
	session := &testReadSession{root: "/media", capabilities: mediapkg.Capabilities{Read: mediapkg.AccessConcurrentRandom}}
	source := &copyItems{failures: new(mediapkg.ReadFailures), runner: runner, mediaID: copies[0].MediaID, session: session, batch: 1}
	_, err := source.nextPage(ctx)
	require.NoError(t, err)
	cancel()

	// A stopped pager reports the cancellation instead of producing another page.
	_, err = source.nextPage(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// TestRestoreAbandonedItemStaysPending pins the mapping for items the engine could not process or
// abandoned during a graceful stop: the candidate keeps its PENDING status and the attempt
// reports the stopping error.
func TestRestoreAbandonedItemStaysPending(t *testing.T) {
	runner, _, copies := setupVolumeRestore(t, "abandoned", map[string][]byte{"file.txt": []byte("saved")})
	copy := copies[0]

	buffer := startTestBuffer(t, runner)
	item := nativeJob("/media/"+copy.MediaPath, runner.restoreTarget(copy.TargetPath), copy)
	require.NoError(t, buffer.onResults([]transfer.Result{{Job: item, Err: context.Canceled}}))
	require.ErrorIs(t, buffer.Close(), context.Canceled)

	var stored Copy
	require.NoError(t, runner.db.First(&stored, copy.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, stored.Status)
}

// nativeJob is a Restore copy read from a native path.
func nativeJob(source, target string, copy *copyCandidate) *copyJob {
	return &copyJob{
		BoundSource: mediapkg.NewBoundSource(copy.MediaPath, mediapkg.SourceRef{Path: source}, copy.StorageMetadata, copy.Size, nil),
		target:      target, copy: copy,
	}
}
