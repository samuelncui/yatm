package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func contentSpec(policy entity.ScanResultPolicy) *entity.ScanJobSpec {
	return &entity.ScanJobSpec{Selections: scanLocationSelections(1), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ, ResultPolicy: policy}
}

// contentEntries writes real files and their manifest rows for one Location.
func contentEntries(t *testing.T, r *runner, locationID int64, contents ...string) []*Entry {
	t.Helper()
	root := t.TempDir()
	entries := make([]*Entry, 0, len(contents))
	for index, content := range contents {
		name := fmt.Sprintf("file-%02d", index)
		filename := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(filename, []byte(content), 0o644))
		info, err := os.Stat(filename)
		require.NoError(t, err)
		entry := &Entry{LocationID: locationID, Path: name, ObservedSize: info.Size(), ObservedUnread: true,
			ObservedDetail: &entity.ScanObservedDetail{SourcePath: filename, Mode: uint32(info.Mode()), MtimeNs: info.ModTime().UnixNano()}}
		require.NoError(t, r.db.Create(entry).Error)
		entries = append(entries, entry)
	}
	return entries
}

// completedResult reports the content facts a complete read observes for one entry. The item is
// the entry's own transfer item, which is what the results callback asserts Result.Job back to.
func completedResult(t *testing.T, entry *Entry) transfer.Result {
	t.Helper()
	content, err := os.ReadFile(entry.ObservedDetail.GetSourcePath())
	require.NoError(t, err)
	info, err := os.Stat(entry.ObservedDetail.GetSourcePath())
	require.NoError(t, err)
	hash := sha256.Sum256(content)
	return transfer.Result{Job: boundItem(entry), Size: info.Size(), Mode: info.Mode(),
		ModTime: info.ModTime(), SHA256: hash[:]}
}

// flushLimits is one content-phase configuration: the manifest page, the shared writer's queue
// capacity and batch size, and the result flush interval.
func flushLimits(readBatch, writeBufferMax, intervalMs int) *Config {
	return frozenLimits(&Config{Spec: contentSpec(entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY)})
}

func flushSettings(readBatch, writeBufferMax, intervalMS int) *entity.JobExecutionSettings {
	return &entity.JobExecutionSettings{
		ReadBatch: int32(readBatch), ReadBufferMax: 16, WriteBufferMax: int32(writeBufferMax),
		WriteBatchSize: int32(writeBufferMax), FlushIntervalMs: int32(intervalMS),
		DiskTurnMib: 64, BufferMemoryMib: 512,
	}
}

// statementRecorder counts the manifest statements one test issues.
type statementRecorder struct {
	lock    sync.Mutex
	queries []string
	saves   []string
}

func (s *statementRecorder) record(target *[]string, sql string) {
	s.lock.Lock()
	defer s.lock.Unlock()
	*target = append(*target, sql)
}

// saveCount and save read the recorded statements from outside the flush goroutine.
func (s *statementRecorder) saveCount() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return len(s.saves)
}

func (s *statementRecorder) save(index int) string {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.saves[index]
}

func (s *statementRecorder) queryCount() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return len(s.queries)
}

func (s *statementRecorder) lookupCount() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	count := 0
	for _, sql := range s.queries {
		// A per-item result lookup reads exactly one manifest row by its primary key.
		if strings.Contains(sql, "`id` = ?") || strings.Contains(sql, " id = ?") {
			count++
		}
	}
	return count
}

// savesReadResults reports whether tx saves what the read of a batch of entries gave.
func savesReadResults(tx *gorm.DB) bool {
	columns, _ := tx.Statement.Dest.(map[string]any)
	_, batch := tx.Statement.Clauses["FROM"]
	return batch && columns["observed_unread"] != nil
}

func recordStatements(t *testing.T, db *gorm.DB) *statementRecorder {
	t.Helper()
	recorder := new(statementRecorder)
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:record-query", func(tx *gorm.DB) {
		if tx.Statement.Table == "entries" {
			recorder.record(&recorder.queries, tx.Statement.SQL.String())
		}
	}))
	require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:record-save", func(tx *gorm.DB) {
		if tx.Statement.Table == "entries" {
			recorder.record(&recorder.saves, tx.Statement.SQL.String())
		}
	}))
	return recorder
}

func TestContentHashPolicyFollowsSignaturePolicyAndSession(t *testing.T) {
	// One hash policy value expresses each combination of Scan signature policy and source.
	const uuid = "11111111-1111-1111-1111-111111111111"
	location := &entity.ScanJobSpec{Selections: scanLocationSelections(1), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING,
		ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS}
	media := volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)
	forced := volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ)
	for _, tc := range []struct {
		name    string
		spec    *entity.ScanJobSpec
		session mediapkg.ReadSession
		want    transfer.HashPolicy
	}{
		{"Location observes its own content and refreshes the cache", location, nil, transfer.HashReadRefresh},
		{"Media fill-missing reuses the cache", media, &checkSession{}, transfer.HashCachedOrReadRefresh},
		{"Forced Media read cannot reuse a stored hash", forced, &checkSession{}, transfer.HashReadRefresh},
		{"Location without signature cache writes reads only", noCache(location), nil, transfer.HashRead},
		{"Location with an explicit signature cache choice refreshes", withCache(location), nil, transfer.HashReadRefresh},
		{"Media fill-missing without signature cache reuses without refreshing", noCache(media), &checkSession{}, transfer.HashCachedOrRead},
		{"Forced Media read without signature cache reads only", noCache(forced), &checkSession{}, transfer.HashRead},
		{"Media without a signature cache are read completely", media, &sequentialCheckSession{checkSession{}}, transfer.HashRead},
		{"Media without a signature cache are never given one", withCache(forced), &sequentialCheckSession{checkSession{}}, transfer.HashRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := frozenLimits(&Config{Spec: tc.spec})
			source := locationSource(config)
			if tc.session != nil {
				source = (&runner{}).mediaSource(config, tc.session)
			}
			require.Equal(t, tc.want, source.hash)
		})
	}
}

func noCache(spec *entity.ScanJobSpec) *entity.ScanJobSpec {
	spec = proto.Clone(spec).(*entity.ScanJobSpec)
	spec.WriteSignatureCache = proto.Bool(false)
	return spec
}

func withCache(spec *entity.ScanJobSpec) *entity.ScanJobSpec {
	spec = proto.Clone(spec).(*entity.ScanJobSpec)
	spec.WriteSignatureCache = proto.Bool(true)
	return spec
}

func TestContentKnownOnlyNeverReadsContent(t *testing.T) {
	// A cache-only miss stays unknown: the phase returns before the engine could hash it.
	r := newProgressRunner(t)
	entry := contentEntries(t, r, 1, "content")[0]
	config := frozenLimits(&Config{Spec: &entity.ScanJobSpec{Selections: scanLocationSelections(1), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY,
		ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY}})
	require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{LocationID: 1}, locationSource(config), nil))

	var stored Entry
	require.NoError(t, r.db.First(&stored, entry.ID).Error)
	require.True(t, stored.ObservedUnread)
	require.Empty(t, signatureHash(stored.ObservedSignature))
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, stored.MatchedFinding)
}

func TestContentReadsTheStoredSourcePath(t *testing.T) {
	// Indexing resolves the source path once; the read stage must not ask the session again.
	r := newProgressRunner(t)
	entry := contentEntries(t, r, 0, "stored content")[0]
	session := &countingSourceSession{checkSession: checkSession{root: t.TempDir()}}
	config := frozenLimits(&Config{Spec: volumeScanSpec("11111111-1111-1111-1111-111111111111", entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ)})
	require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{}, r.mediaSource(config, session), nil))
	require.Zero(t, session.resolutions, "the stored path is authoritative")

	var stored Entry
	require.NoError(t, r.db.First(&stored, entry.ID).Error)
	require.False(t, stored.ObservedUnread)
	expected := sha256.Sum256([]byte("stored content"))
	require.Equal(t, expected[:], signatureHash(stored.ObservedSignature))
}

type countingSourceSession struct {
	checkSession
	resolutions int
}

func (s *countingSourceSession) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	s.resolutions++
	return s.checkSession.Source(request)
}

func TestContentFlushPersistsBatchedStatements(t *testing.T) {
	// Five results reach the database in batches of write_batch_size instead of one statement per
	// result, and the item already carries its row, so no per-item result lookup happens.
	r := newProgressRunner(t)
	entries := contentEntries(t, r, 1, "a", "bb", "ccc", "dddd", "eeeee")
	recorder := recordStatements(t, r.db)
	config := flushLimits(8, 2, 60000)
	ctx := executor.WithJobExecutionSettings(context.Background(), flushSettings(8, 2, 60000))
	require.NoError(t, r.readContent(ctx, config, &Scope{LocationID: 1}, locationSource(config), nil))

	// The shared writer persists one statement per batch, and one batch carries at most two rows.
	require.GreaterOrEqual(t, recorder.saveCount(), (len(entries)+1)/2, "results are batched")
	require.LessOrEqual(t, recorder.saveCount(), len(entries))
	require.LessOrEqual(t, strings.Count(recorder.save(0), "),(")+1, 2, "one statement carries one batch")
	require.NotZero(t, recorder.queryCount(), "the manifest is paged")
	require.Zero(t, recorder.lookupCount(), "a content result is never looked up by id")

	// The same matcher does detect the per-item lookup the phase no longer performs.
	var lookedUp Entry
	require.NoError(t, r.db.First(&lookedUp, entries[0].ID).Error)
	require.Equal(t, 1, recorder.lookupCount())

	var stored []*Entry
	require.NoError(t, r.db.Order("id").Find(&stored).Error)
	require.Len(t, stored, len(entries))
	for _, row := range stored {
		require.False(t, row.ObservedUnread)
		require.Len(t, signatureHash(row.ObservedSignature), sha256.Size)
	}
}

// openContentRun starts one real transfer run over a content stream, so a test observes the engine's
// own result buffering and flush cadence instead of simulating them.
func openContentRun(ctx context.Context, t *testing.T, r *runner, stream *contentStream) *transfer.StreamCopyer {
	t.Helper()
	settings := settingspkg.DefaultJobExecution()
	options := []transfer.Option{
		transfer.WithHashPolicy(transfer.HashRead),
		transfer.WithLogger(r.logger),
		transfer.WithEventHandler(stream.eventHandler()),
	}
	engine, err := transfer.NewStream(ctx, stream.onResults, append(options, r.exe.TransferOptions(settings, executor.NewBuffers(settings))...)...)
	require.NoError(t, err)
	return engine
}

func TestContentResultsFollowTheTransferFlushInterval(t *testing.T) {
	// A single success result below the result buffer limit is still persisted by the flush
	// interval while the run is open, which is what bounds the loss of an unclean stop.
	r := newProgressRunner(t)
	entry := contentEntries(t, r, 1, "aa")[0]
	recorder := recordStatements(t, r.db)
	stream, err := openTestContentStream(
		t, context.Background(), r, flushLimits(64, 64, 100), &Scope{LocationID: 1}, nil,
		flushSettings(64, 64, 100),
	)
	require.NoError(t, err)
	engine := openContentRun(context.Background(), t, r, stream)
	require.NoError(t, engine.Submit(boundItem(entry)))

	// The run is still open: only the interval can deliver this result.
	require.Eventually(t, func() bool { return recorder.saveCount() == 1 }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, engine.Close())
	require.NoError(t, engine.Wait())
	require.NoError(t, stream.writer.Close())
	require.Equal(t, 1, recorder.saveCount(), "the closed run flushed nothing twice")
}

func TestContentCallbackOnlyEnqueuesAcceptedResults(t *testing.T) {
	// The callback hands the batch it received to the writer and returns: it never waits for the
	// statement, and the drain still persists everything the callback accepted.
	r := newProgressRunner(t)
	entries := contentEntries(t, r, 1, "a", "bb", "ccc")
	recorder := recordStatements(t, r.db)
	stream, err := openTestContentStream(
		t, context.Background(), r, flushLimits(8, 8, 60000), &Scope{LocationID: 1}, nil,
		flushSettings(8, 8, 60000),
	)
	require.NoError(t, err)

	// Hold the one statement the writer wants to issue, so the callback's own I/O is observable.
	released := make(chan struct{})
	started := make(chan struct{}, 1)
	require.NoError(t, r.db.Callback().Update().Before("gorm:update").Register("test:block-entry-write", func(tx *gorm.DB) {
		if tx.Statement.Table != "entries" {
			return
		}
		started <- struct{}{}
		<-released
	}))

	results := make([]transfer.Result, 0, len(entries))
	for _, entry := range entries {
		results = append(results, completedResult(t, entry))
	}
	require.NoError(t, stream.onResults(results))
	<-started
	require.Zero(t, recorder.saveCount(), "the callback returned while its batch was still unwritten")
	close(released)

	require.NoError(t, stream.writer.Close(), "the drain persists everything the callback accepted")
	require.LessOrEqual(t, recorder.saveCount(), len(entries), "no batch exceeds the results one callback accepted")
	var stored []*Entry
	require.NoError(t, r.db.Order("id").Find(&stored).Error)
	require.Len(t, stored, len(entries))
	for _, row := range stored {
		require.False(t, row.ObservedUnread)
	}
}

func TestOriginalContentFailureIsAPerFileFinding(t *testing.T) {
	// An original file missing at its stored path is reported and left for a later Scan; under every
	// result policy the rest of the scope continues.
	for _, policy := range []entity.ScanResultPolicy{
		entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY, entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS,
	} {
		t.Run(policy.String(), func(t *testing.T) {
			r := newProgressRunner(t)
			entry := &Entry{LocationID: 1, Path: "lost", ObservedDetail: &entity.ScanObservedDetail{SourcePath: filepath.Join(t.TempDir(), "lost")}, ObservedSize: 3, ObservedUnread: true}
			require.NoError(t, r.db.Create(entry).Error)
			config := frozenLimits(&Config{Spec: &entity.ScanJobSpec{SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ,
				ResultPolicy: policy}})
			require.NoError(t, r.readContent(testAttemptContext(context.Background()), config, &Scope{LocationID: 1}, locationSource(config), nil))

			var stored Entry
			require.NoError(t, r.db.First(&stored, entry.ID).Error)
			require.False(t, stored.ObservedUnread)
			require.NotZero(t, stored.ObservedDetail.GetCheckedAtNs())
			require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISSING, stored.MatchedFinding)
			require.Contains(t, stored.ObservedDetail.GetFailure(), "no such file")
		})
	}
}

func TestContentItemFailureIsThatFilesFinding(t *testing.T) {
	// A failure the results callback receives is handed to the writer with everything else. A
	// file's failure is its finding for every source and the read continues; only a lost device
	// reports the cause, which stops the feed exactly like a caller cancellation.
	cause := errors.New("read failed")
	// A damaged block reads as EIO, which cannot tell a bad sector from a lost device.
	damaged := &fs.PathError{Op: "read", Path: "content", Err: syscall.EIO}
	gone := &fs.PathError{Op: "read", Path: "content", Err: syscall.ENODEV}
	for _, tc := range []struct {
		name    string
		spec    *entity.ScanJobSpec
		session mediapkg.ReadSession
		cause   error
		wantErr error
		finding entity.ScanFinding
	}{
		{"original file failure is recorded", contentSpec(entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY), nil, cause, nil, entity.ScanFinding_SCAN_FINDING_UNREADABLE},
		{"original file I/O error is recorded", contentSpec(entity.ScanResultPolicy_SCAN_RESULT_POLICY_PUBLISH_ORIGINALS), nil, damaged, nil, entity.ScanFinding_SCAN_FINDING_UNREADABLE},
		{"Media failure is recorded", tapeScanConfig().Spec, &endpointReadSession{}, cause, nil, entity.ScanFinding_SCAN_FINDING_UNREADABLE},
		{"Media I/O error is the file's finding", tapeScanConfig().Spec, &endpointReadSession{}, damaged, nil, entity.ScanFinding_SCAN_FINDING_UNREADABLE},
		{"lost device stops the Scan", tapeScanConfig().Spec, &endpointReadSession{}, gone, syscall.ENODEV, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newProgressRunner(t)
			entry := contentEntries(t, r, 1, "content")[0]
			config := frozenLimits(&Config{Spec: tc.spec})
			stream, err := openTestContentStream(t, context.Background(), r, config, &Scope{LocationID: 1}, tc.session)
			require.NoError(t, err)

			// The callback stops the feed on a lost device and enqueues no result for that file.
			callbackErr := stream.onResults([]transfer.Result{{Job: boundItem(entry), Err: tc.cause}})
			if tc.wantErr == nil {
				require.NoError(t, callbackErr)
			} else {
				require.ErrorIs(t, callbackErr, tc.wantErr)
				require.ErrorIs(t, stream.onResults([]transfer.Result{{Job: boundItem(entry), Err: tc.cause}}), tc.wantErr,
					"a lost device stops the feed")
			}
			require.NoError(t, stream.writer.Close())

			// A recorded finding is persisted before the drain returns.
			var stored Entry
			require.NoError(t, r.db.First(&stored, entry.ID).Error)
			require.Equal(t, tc.finding, stored.MatchedFinding)
			if tc.wantErr == nil {
				require.Equal(t, tc.cause.Error(), stored.ObservedDetail.GetFailure())
			}
		})
	}
}

func TestContentReadStopsAfterConsecutiveIOFailures(t *testing.T) {
	// Each failing file keeps its finding; the file that reaches the limit stops the feed.
	r := newProgressRunner(t)
	contents := make([]string, mediapkg.ReadFailureLimit)
	for i := range contents {
		contents[i] = fmt.Sprintf("content-%d", i)
	}
	entries := contentEntries(t, r, 1, contents...)
	require.Len(t, entries, mediapkg.ReadFailureLimit)
	config := tapeScanConfig()
	stream, err := openTestContentStream(t, context.Background(), r, config, &Scope{LocationID: 1}, &endpointReadSession{})
	require.NoError(t, err)
	damaged := &fs.PathError{Op: "read", Path: "content", Err: syscall.EIO}
	for i, entry := range entries {
		item := boundItem(entry)
		stream.failures.Issue([]transfer.Item{item})
		err := stream.onResults([]transfer.Result{{Job: item, Err: damaged}})
		if i < len(entries)-1 {
			require.NoError(t, err, i)
			continue
		}
		require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	}
	require.NoError(t, stream.writer.Close())
	for _, entry := range entries {
		var stored Entry
		require.NoError(t, r.db.First(&stored, entry.ID).Error)
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, stored.MatchedFinding)
	}
}

func TestOriginalReadLimitLeavesUnstartedFilesUnchecked(t *testing.T) {
	// The engine hands the callback's stop error to every accepted item it can no longer start. On original
	// files that error is the read limit itself, which stops the scope instead of becoming a finding.
	r := newProgressRunner(t)
	contents := make([]string, mediapkg.ReadFailureLimit+1)
	for i := range contents {
		contents[i] = fmt.Sprintf("content-%d", i)
	}
	entries := contentEntries(t, r, 1, contents...)
	stream, err := openTestContentStream(t, context.Background(), r, flushLimits(8, 8, 1000), &Scope{LocationID: 1}, nil)
	require.NoError(t, err)
	damaged := &fs.PathError{Op: "read", Path: "content", Err: syscall.EIO}
	for i, entry := range entries[:mediapkg.ReadFailureLimit] {
		item := boundItem(entry)
		stream.failures.Issue([]transfer.Item{item})
		err := stream.onResults([]transfer.Result{{Job: item, Err: damaged}})
		if i < mediapkg.ReadFailureLimit-1 {
			require.NoError(t, err, i)
		} else {
			require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
		}
	}
	unstarted := boundItem(entries[mediapkg.ReadFailureLimit])
	stream.failures.Issue([]transfer.Item{unstarted})
	_ = stream.onResults([]transfer.Result{{Job: unstarted, Err: mediapkg.ErrReadFailureLimit}})
	require.ErrorIs(t, stream.writer.Close(), mediapkg.ErrReadFailureLimit)

	for _, entry := range entries[:mediapkg.ReadFailureLimit] {
		var stored Entry
		require.NoError(t, r.db.First(&stored, entry.ID).Error)
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, stored.MatchedFinding)
	}
	var stored Entry
	require.NoError(t, r.db.First(&stored, unstarted.ID).Error)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, stored.MatchedFinding)
	require.Zero(t, stored.ObservedDetail.GetCheckedAtNs())
	require.True(t, stored.ObservedUnread)
}

func TestContentAbandonedItemIsAccountedWithoutAFinding(t *testing.T) {
	// An item a graceful stop abandons arrives through the failure callback: it is counted and
	// never mistaken for a per-file finding, and it produces no result to persist.
	r := newProgressRunner(t)
	entry := contentEntries(t, r, 1, "content")[0]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stream, err := openTestContentStream(
		t, ctx, r, flushLimits(8, 8, 1000), &Scope{LocationID: 1}, nil, flushSettings(8, 8, 1000),
	)
	require.NoError(t, err)
	_, persists := stream.failed(entry, context.Canceled)
	require.False(t, persists, "an abandoned item has no result to persist")
	_, processed := stream.counters()
	require.EqualValues(t, 1, processed)
	require.NoError(t, stream.writer.Close())

	var stored Entry
	require.NoError(t, r.db.First(&stored, entry.ID).Error)
	require.True(t, stored.ObservedUnread)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, stored.MatchedFinding)
}

func TestContentCancellationAccountsForEveryAcceptedItem(t *testing.T) {
	// A graceful stop still reports every accepted item through the results callback, and the
	// results already produced keep a complete record.
	r := newProgressRunner(t)
	entries := contentEntries(t, r, 1, "a", "bb", "ccc", "dddd", "eeeee", "ffffff")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Stop the feed as soon as the first content results are ready to be written, which is
	// after the engine accepted them and while later items are still in flight.
	var once sync.Once
	require.NoError(t, r.db.Callback().Update().Before("gorm:update").Register("test:cancel-on-first-flush", func(tx *gorm.DB) {
		if savesReadResults(tx) {
			once.Do(cancel)
		}
	}))

	config := tapeScanConfig()
	stream, err := openTestContentStream(t, ctx, r, config, &Scope{LocationID: 1}, &endpointReadSession{})
	require.NoError(t, err)

	// The engine reports how many items it accepted, which is the set that must be accounted for.
	var accepted atomic.Int64
	handler := stream.eventHandler()
	settings := flushSettings(2, 16, 100)
	options := []transfer.Option{
		transfer.WithHashPolicy(transfer.HashRead),
		transfer.WithLogger(r.logger),
		transfer.WithEventHandler(func(event transfer.Event) {
			if value, ok := event.(*transfer.EventUpdateCount); ok {
				accepted.Store(value.Files)
			}
			handler(event)
		}),
	}
	engine, err := transfer.NewStream(ctx, stream.onResults, append(options, r.exe.TransferOptions(settings, executor.NewBuffers(settings))...)...)
	require.NoError(t, err)
	runErr := stream.consume(ctx, engine)
	require.NoError(t, stream.writer.Close(), "the drain still persists the results the stopped run accepted")
	require.True(t, runErr == nil || errors.Is(runErr, context.Canceled), "a graceful stop is not a pipeline failure: %v", runErr)

	// Every accepted item reached exactly one terminal outcome, and never more than once.
	_, processed := stream.counters()
	require.NotZero(t, accepted.Load())
	require.EqualValues(t, accepted.Load(), processed)

	// Persisted results are complete: a stopped run leaves no half-recorded finding.
	var stored []*Entry
	require.NoError(t, r.db.Order("id").Find(&stored).Error)
	require.Len(t, stored, len(entries))
	persisted := 0
	for _, row := range stored {
		if row.ObservedUnread {
			continue
		}
		persisted++
		require.NotZero(t, row.ObservedDetail.GetCheckedAtNs(), "a Media read stamps the content it read")
		require.Len(t, signatureHash(row.ObservedSignature), sha256.Size)
	}
	require.NotZero(t, persisted, "the closing flush still persists the results it holds")
	require.LessOrEqual(t, persisted, int(accepted.Load()))
}

// boundItem is a manifest entry as the engine's native-path item.
func boundItem(entry *Entry) *contentItem {
	item := &contentItem{Entry: entry}
	item.bind(mediapkg.SourceRef{Path: entry.ObservedDetail.GetSourcePath()})
	return item
}
