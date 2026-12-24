package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// slowPreviewer blocks one source until released and counts the others.
type slowPreviewer struct {
	scanPreviewer
	slow     string
	release  chan struct{}
	finished atomic.Int64
	active   atomic.Int64
	peak     atomic.Int64
}

func (p *slowPreviewer) Exists([]byte) (bool, error) { return false, nil }

func (p *slowPreviewer) Generate(ctx context.Context, name string, hash []byte, size, mtime int64, update bool, settings *entity.PreviewJobSettings) ([]byte, error) {
	active := p.active.Add(1)
	defer p.active.Add(-1)
	for peak := p.peak.Load(); active > peak && !p.peak.CompareAndSwap(peak, active); peak = p.peak.Load() {
	}
	if name == p.slow {
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer p.finished.Add(1)
	return []byte{1}, nil
}

func TestScanSlowPreviewHoldsOnlyItsOwnSlot(t *testing.T) {
	// One slow file must not idle the other slots at a page boundary: every other file of later
	// pages still completes while it runs, within the traversal's concurrency bound.
	previews := &slowPreviewer{slow: "/source/file-0000.jpg", release: make(chan struct{})}
	exe, _ := setupAnalyzeWithPreview(t, previews)
	r := newJobRunner(t, exe)
	r.phase = entity.JobPhase_JOB_PHASE_GENERATING_PREVIEWS
	count := batchSize*2 + 10
	for index := 0; index < count; index++ {
		require.NoError(t, r.db.Create(&Entry{Path: fmt.Sprintf("file-%04d.jpg", index),
			ObservedDetail: &entity.ScanObservedDetail{SourcePath: fmt.Sprintf("/source/file-%04d.jpg", index)}, ObservedSize: 1,
			ObservedSignature: testSignature(sha256Sum(fmt.Sprint(index)), 1)}).Error)
	}

	// Every content fact is already saved, as after the content stage returned.
	settled := newSettledRows()
	settled.finish(int64(count))
	done := make(chan error, 1)
	go func() {
		done <- r.generatePreviews(context.Background(), &Config{Spec: &entity.ScanJobSpec{
			PreviewPolicy: entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY}}, &Scope{}, settled)
	}()
	require.Eventually(t, func() bool { return previews.finished.Load() == int64(count-1) }, 10*time.Second, time.Millisecond,
		"files of later pages finish while the first page's slow file still runs")
	close(previews.release)
	require.NoError(t, <-done)
	require.EqualValues(t, count, previews.finished.Load())
	require.LessOrEqual(t, previews.peak.Load(), int64(previewConcurrency), "the traversal keeps its concurrency bound")
	require.EqualValues(t, count, r.previewOutcomes.ready)
}

func TestScanPreviewFollowsSavedContentFacts(t *testing.T) {
	// Preview reaches a row only when every lower row the content stage reads has saved its facts.
	r := newProgressRunner(t)
	for index := 1; index <= 5; index++ {
		require.NoError(t, r.db.Create(&Entry{ID: int64(index), Path: fmt.Sprint(index)}).Error)
	}
	settled := newSettledRows()
	settled.submit([]int64{2, 4})
	var lock sync.Mutex
	var seen []int64
	visited := func() []int64 { lock.Lock(); defer lock.Unlock(); return append([]int64(nil), seen...) }
	done := make(chan error, 1)
	go func() {
		done <- r.eachPreviewEntry(context.Background(), &Scope{}, settled, func(_ context.Context, row *Entry) error {
			lock.Lock()
			seen = append(seen, row.ID)
			lock.Unlock()
			return nil
		})
	}()
	require.Eventually(t, func() bool { return len(visited()) == 1 }, time.Second, time.Millisecond)
	settled.save([]int64{4})
	time.Sleep(20 * time.Millisecond)
	require.Equal(t, []int64{1}, visited(), "row 3 waits behind unsaved row 2")
	settled.save([]int64{2})
	require.Eventually(t, func() bool { return len(visited()) == 4 }, time.Second, time.Millisecond)
	settled.finish(5)
	require.NoError(t, <-done)
	require.ElementsMatch(t, []int64{1, 2, 3, 4, 5}, visited())
}

func TestScanContentStageAdvancesThePreviewBound(t *testing.T) {
	// The real read submits its pages in ID order and advances the bound as the writer saves them.
	r := newProgressRunner(t)
	entries := contentEntries(t, r, 1, "a", "bb", "ccc")
	settled := newSettledRows()
	config := &Config{Spec: &entity.ScanJobSpec{Selections: scanLocationSelections(1),
		SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ, ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY}}
	require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{LocationID: 1}, locationSource(config), settled))
	bound, final, err := settled.wait(context.Background(), 0)
	require.NoError(t, err)
	require.False(t, final)
	require.Equal(t, entries[len(entries)-1].ID, bound)
}

func TestScanPreviewFailureDoesNotStopTheContentRead(t *testing.T) {
	// Overlapping Preview fails the scope only after the content stage finished and saved its facts.
	previews := &scanPreviewer{fail: true}
	exe, source := setupAnalyzeWithPreview(t, previews)
	for index := 0; index < 20; index++ {
		writeAnalyzeFile(t, source, fmt.Sprintf("file-%02d.jpg", index), fmt.Sprint(index))
	}
	r, _ := runAnalysis(t, exe, &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY,
		Selections: scanLocationSelections(source.ID), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ,
		PreviewPolicy: entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY})
	job, err := exe.GetJob(context.Background(), r.job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, "Preview generator failures are per-item findings")
	var unread, failed int64
	require.NoError(t, r.db.Model(&Entry{}).Where("observed_unread = ?", true).Count(&unread).Error)
	require.NoError(t, r.db.Model(&Entry{}).Where("preview_error <> ''").Count(&failed).Error)
	require.Zero(t, unread)
	require.EqualValues(t, 20, failed)
}

func TestScanReadFailureStopsPreviewBeforeTheComparison(t *testing.T) {
	// A failed read stops Preview before the Job compares what the read observed, so Preview does
	// no work and records no failure for a scope that has already failed.
	ctx := context.Background()
	previews := &scanPreviewer{}
	exe, volume, media := setupScanExecutorWithPreview(t, previews)

	// The unchanged image has a valid signature cache entry and needs no read, so Preview reaches it
	// while the new file is still read.
	modified := time.Unix(10, 0)
	image := sha256.Sum256([]byte("image"))
	commitScanPositions(t, exe, media, &library.MediaFile{Path: "a.jpg", Size: 5, Mode: 0o644, ModTime: modified, Hash: image[:]})
	writeScanFile(t, volume.Root, "a.jpg", []byte("image"), 0o644, modified)
	writeScanFile(t, volume.Root, "z.bin", []byte("new"), 0o644, modified)
	primeSignatureCache(t, filepath.Join(volume.Root, "a.jpg"))
	if _, valid, err := signature.ReadCached(filepath.Join(volume.Root, "a.jpg")); err != nil || !valid {
		t.Skip("temporary filesystem does not support signature xattrs")
	}
	spec := volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
	spec.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY
	id, _ := createPausedScanJob(t, exe, volume, spec)
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)

	// Preview runs until it is stopped, then records whether the comparison already classified rows.
	started := make(chan struct{})
	var once sync.Once
	var stopped, comparedFirst atomic.Bool
	previews.before = func(ctx context.Context) {
		once.Do(func() { close(started) })
		select {
		case <-ctx.Done():
			stopped.Store(true)
		case <-time.After(time.Minute):
			return
		}
		var classified int64
		require.NoError(t, r.db.Model(&Entry{}).Where("matched_change != ?", entity.ScanChange_SCAN_CHANGE_UNSPECIFIED).Count(&classified).Error)
		comparedFirst.Store(classified > 0)
	}
	// Saving the read's results fails once Preview has started, which stops the read. The save
	// waits before it opens its transaction: the Job database has one connection, and Preview
	// needs it to find the file it starts with.
	saveFailed := errors.New("saving read results failed")
	require.NoError(t, r.db.Callback().Create().Before("gorm:begin_transaction").Register("test:fail-read-save", func(tx *gorm.DB) {
		if _, upsert := tx.Statement.Clauses["ON CONFLICT"]; !upsert {
			return
		}
		select {
		case <-started:
		case <-time.After(time.Minute):
		}
		_ = tx.AddError(saveFailed)
	}))
	session := &inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"a.jpg", "z.bin"}}
	err = r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session)
	require.ErrorIs(t, err, saveFailed)
	require.True(t, stopped.Load(), "the read failure stops Preview")
	require.False(t, comparedFirst.Load(), "Preview stops before the comparison")

	// The comparison still classifies what the read observed; the file whose result was not saved
	// stays unread.
	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, rows[0].MatchedChange)
	require.True(t, unreadResult(rows[1].MatchedChange, rows[1].MatchedFinding))
}

func TestMediaScanStoppedWhilePreviewFinishesAppliesItsResult(t *testing.T) {
	// A stop while Preview finishes comes after a complete comparison, so the result is applied
	// before the stop fails the Scan.
	ctx := context.Background()
	previews := &scanPreviewer{}
	exe, volume, media := setupScanExecutorWithPreview(t, previews)
	writeScanFile(t, volume.Root, "z.jpg", []byte("new"), 0o644, time.Unix(10, 0))
	spec := volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
	spec.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY
	id, _ := createPausedScanJob(t, exe, volume, spec)
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)

	// Preview stops the attempt once the comparison has classified the read.
	attempt, cancel := context.WithCancel(testAttemptContext(ctx))
	defer cancel()
	previews.before = func(context.Context) {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var classified int64
			require.NoError(t, r.db.Model(&Entry{}).Where("matched_change != ?", entity.ScanChange_SCAN_CHANGE_UNSPECIFIED).Count(&classified).Error)
			if classified > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
	}
	session := &inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"z.jpg"}}
	require.ErrorIs(t, r.readMediaScope(attempt, &config, &Scope{}, session), context.Canceled)
	health, _ := recordedHealth(t, exe, media.ID)
	require.Equal(t, map[string]entity.PositionHealth{"z.jpg": entity.PositionHealth_POSITION_HEALTH_HEALTHY}, health)
	job, err := exe.GetJob(ctx, id)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Checkpoint)
}
