package archive

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// archiveStorageDevice supplies only in-memory record settlement, never a native Tape descriptor.
type archiveStorageDevice struct {
	issued, settle chan struct{}
	writes, marks  atomic.Int32
	writeErr       error
	acceptedError  bool
	markErr        error
}

func (d *archiveStorageDevice) Write(_ context.Context, data []byte) (tape.RecordResult, error) {
	// Hold one submitted WRITE so the test can inspect staging before physical settlement.
	if d.writes.Add(1) == 1 && d.issued != nil {
		close(d.issued)
		<-d.settle
	}

	// Distinguish an unknown command result from a fully accepted command carrying cancellation.
	if d.writeErr != nil && !d.acceptedError {
		return tape.RecordResult{}, d.writeErr
	}
	return tape.RecordResult{AcceptedKnown: true, Bytes: len(data)}, d.writeErr
}

func (d *archiveStorageDevice) Filemarks(context.Context, uint32) error {
	d.marks.Add(1)
	return d.markErr
}

func (*archiveStorageDevice) Read(context.Context, []byte) (tape.RecordResult, error) {
	return tape.RecordResult{}, errors.New("unexpected fixture READ")
}

func (*archiveStorageDevice) Rewind(context.Context) error {
	return errors.New("unexpected fixture REWIND")
}
func (*archiveStorageDevice) Space(context.Context, byte, int32) error {
	return errors.New("unexpected fixture SPACE")
}

func archiveStorageDescriptor() *mediapkg.Descriptor {
	return &mediapkg.Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "STG001", CreateTime: time.Unix(1, 0),
		Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 512<<10), "")}
}

func TestArchiveTarStagedStorageWaitsForPhysicalCompletion(t *testing.T) {
	for _, failure := range []string{"none", "unknown WRITE", "accepted cancellation", "filemark", "cleanup"} {
		t.Run(failure, func(t *testing.T) {
			// Capture ordinary inputs, then make one original unavailable before the engine opens it.
			ctx := context.Background()
			exe := setupTestExecutor(t, executor.Scripts{})
			for _, name := range []string{"a-first", "b-missing", "c-last"} {
				require.NoError(t, os.WriteFile(filepath.Join(exe.Paths().Source, name), []byte(name), 0600))
			}
			job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"."}})
			waitIndexed(t, exe, job.ID)
			value, err := exe.GetJobRunner(ctx, job.ID)
			require.NoError(t, err)
			runner := value.(*jobArchiveRunner)
			require.NoError(t, os.Remove(filepath.Join(exe.Paths().Source, "b-missing")))

			// Inject the physical completion outcome without a native device or command retry.
			device := &archiveStorageDevice{issued: make(chan struct{}), settle: make(chan struct{})}
			var settle sync.Once
			release := func() { settle.Do(func() { close(device.settle) }) }
			t.Cleanup(release)
			cause := errors.New("injected " + failure)
			if failure == "unknown WRITE" {
				device.writeErr = &tape.UncertainError{Cause: cause}
			}
			if failure == "accepted cancellation" {
				cause = context.Canceled
				device.writeErr, device.acceptedError = cause, true
			}
			if failure == "filemark" {
				device.markErr = cause
			}
			cleanups := atomic.Int32{}
			session, err := mediapkg.NewTarWriteSession(device, mediapkg.TarSessionOptions{
				Media: archiveStorageDescriptor(), Mode: tape.RecordMode{MaximumBytes: 512 << 10}, TapeFile: 1,
				Release: func(context.Context) error {
					cleanups.Add(1)
					if failure == "cleanup" {
						return cause
					}
					return nil
				},
			})
			require.NoError(t, err)
			target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "STG001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT}
			finished := make(chan error, 1)
			require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(ctx context.Context, _ executor.Runner) error {
				if err := runner.state.Transition(executor.MediaOperationPreparingMedia); err != nil {
					finished <- err
					return err
				}
				err := runner.archivePreparedMedia(ctx, target, session, nil)
				finished <- err
				return err
			}))

			// The engine and its result writer have drained, but the first packed record has not been accepted yet.
			select {
			case <-device.issued:
			case err := <-finished:
				t.Fatalf("Archive finished before physical settlement: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("Archive did not reach its packed final WRITE")
			}
			var items []*Item
			require.NoError(t, runner.db.Order("target_path").Find(&items).Error)
			require.Len(t, items, 3)
			for _, index := range []int{0, 2} {
				require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, items[index].Status)
				require.NotNil(t, items[index].Result.Storage)
				require.Nil(t, items[index].MediaID)
			}
			require.Zero(t, items[0].Result.Storage.GetTar().OffsetBytes)
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, items[1].Status)
			require.Nil(t, items[1].Result)
			media, _, err := exe.Lib().ListMediaPage(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, media, "provisional item positions cannot publish Catalog copies")
			require.Zero(t, device.marks.Load())

			// Only the ordinary finalization/reconciliation path may turn the two successful items into copies.
			release()
			select {
			case err = <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("Archive failed to settle")
			}
			require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)
			require.EqualValues(t, 1, cleanups.Load())
			require.NoError(t, runner.db.Order("target_path").Find(&items).Error)
			media, _, queryErr := exe.Lib().ListMediaPage(ctx, nil)
			require.NoError(t, queryErr)
			// A WRITE accepted in full before its cancellation settles like an ordinary completion.
			settled := failure == "none" || failure == "accepted cancellation"
			if !settled {
				require.ErrorIs(t, err, cause)
				if failure == "unknown WRITE" {
					require.Zero(t, device.marks.Load(), "an unknown WRITE must not trigger a rescue filemark")
				}
				stored, queryErr := exe.GetJob(ctx, job.ID)
				require.NoError(t, queryErr)
				require.Equal(t, entity.JobStatus_JOB_STATUS_READY, stored.Status, "the existing Media-selection lifecycle is unchanged")
				require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
				require.Empty(t, media)
				for _, item := range items {
					require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
					require.Nil(t, item.Result)
				}
				return
			}
			require.ErrorContains(t, err, "b-missing", "the original that is gone is the reason why the Job still waits")
			if failure != "none" {
				require.ErrorIs(t, err, cause)
			}
			require.Len(t, media, 1)
			positions, err := exe.Lib().ListMediaFilePositions(ctx, media[0].ID, "", 100)
			require.NoError(t, err)
			require.Len(t, positions, 2)
			for _, index := range []int{0, 2} {
				require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, items[index].Status)
				require.Nil(t, items[index].Result)
			}
			require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, items[1].Status)
			require.EqualValues(t, 1, device.writes.Load(), "small members remain packed into one physical record")
			require.NoError(t, filepath.WalkDir(exe.Paths().Work, func(path string, entry os.DirEntry, err error) error {
				require.NoError(t, err)
				require.NotContains(t, entry.Name(), "tar-completed", path)
				return nil
			}))
		})
	}
}

func TestArchiveTarStorageUsesExistingBatchAndFinalizationPass(t *testing.T) {
	// Real transfer results include tar positions before the existing writer persists its configured batches.
	ctx, root := context.Background(), t.TempDir()
	var items []*Item
	for i := range 9 {
		name := fmt.Sprintf("file-%d", i)
		path := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{byte(i)}, i), 0600))
		items = append(items, &Item{ID: int64(i + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: int64(i),
			TargetPath: name, Data: &entity.ArchiveManifestFile{SourcePath: path, FileId: 1}})
	}
	runner := newItemTestRunner(t, items...)
	device := &archiveStorageDevice{}
	session, err := mediapkg.NewTarWriteSession(device, mediapkg.TarSessionOptions{Media: archiveStorageDescriptor(),
		Mode: tape.RecordMode{MaximumBytes: 512 << 10}, TapeFile: 1, Release: func(context.Context) error { return nil }})
	require.NoError(t, err)
	// Each persisted batch is one statement in its transaction.
	var lock sync.Mutex
	statements := make(map[gorm.ConnPool][]string)
	var batches []int
	record := func(kind string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			if _, ok := tx.Statement.ConnPool.(*sql.Tx); !ok {
				return
			}
			lock.Lock()
			statements[tx.Statement.ConnPool] = append(statements[tx.Statement.ConnPool], kind)
			batches = append(batches, int(tx.RowsAffected))
			lock.Unlock()
		}
	}
	callbacks := runner.db.Callback()
	require.NoError(t, callbacks.Query().After("gorm:query").Register("test:batch-query", record("query")))
	require.NoError(t, callbacks.Row().After("gorm:row").Register("test:batch-row", record("row")))
	require.NoError(t, callbacks.Create().After("gorm:create").Register("test:batch-create", record("create")))
	require.NoError(t, callbacks.Update().After("gorm:update").Register("test:batch-update", record("update")))
	reporter := startTestReporter(t, runner)
	engine, err := transfer.NewStream(ctx, reporter.onResults, transfer.WithHashPolicy(transfer.HashRead), transfer.WithResultBatch(4),
		transfer.WithResultFlushInterval(time.Hour), transfer.SetToDevice(transfer.LinearDevice(true)))
	require.NoError(t, err)
	require.NoError(t, (&copySource{failures: new(mediapkg.ReadFailures), reservations: new(mediapkg.Reservations), runner: runner, session: session, pageSize: 3}).consume(ctx, engine))
	require.NoError(t, reporter.Close())
	require.NoError(t, reporter.err())
	for _, kinds := range statements {
		require.Equal(t, []string{"update"}, kinds, "storage joins the STAGED update of a batch without another statement")
	}
	sort.Ints(batches)
	require.Equal(t, []int{1, 4, 4}, batches)
	require.Zero(t, device.writes.Load())
	for _, item := range items {
		require.NotNil(t, runnerItem(t, runner, item.ID).Result.Storage, "transfer results carry tar positions")
	}

	// The original paged path update also filters/corrects storage; no separate inventory lookup remains.
	result, err := session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, result.Inventory)
	counter := &countingLogger{Interface: runner.db.Logger}
	runner.db = runner.db.Session(&gorm.Session{Logger: counter})
	require.NoError(t, runner.reconcileWriteResult(ctx, result))
	require.Equal(t, 2, counter.count(), "the page and end-of-page queries; rows whose storage is unchanged are not rewritten")
	for _, item := range items {
		stored := runnerItem(t, runner, item.ID)
		require.Equal(t, entity.CopyStatus_COPY_STATUS_STAGED, stored.Status)
		require.NotNil(t, stored.Result.Storage)
	}
}

func TestArchiveTarResultsCarryStoredSize(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("compression=%t", enabled), func(t *testing.T) {
			// Each copy result records where the member starts and the bytes its frames occupy, header and trailer
			// included, and names an algorithm only for compressed content.
			ctx, root := context.Background(), t.TempDir()
			write := func(id int64, name string, data []byte) *Item {
				path := filepath.Join(root, name)
				require.NoError(t, os.WriteFile(path, data, 0600))
				return &Item{ID: id, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: int64(len(data)), TargetPath: name,
					Data: &entity.ArchiveManifestFile{SourcePath: path, FileId: 1}}
			}
			items := []*Item{write(1, "large.txt", bytes.Repeat([]byte("compressed tar member "), 4096)), write(2, "small.txt", []byte("as is"))}
			runner := newItemTestRunner(t, items...)
			choice := &mediapkg.Compression{Rule: compression.NewRule(compression.Zstd, enabled, compression.BuiltinExclusions(), nil),
				Stream: compression.StreamOptions{Algorithm: compression.Zstd, Workers: 2}}
			session, err := mediapkg.NewTarWriteSession(&archiveStorageDevice{}, mediapkg.TarSessionOptions{Media: archiveStorageDescriptor(),
				Mode: tape.RecordMode{MaximumBytes: 512 << 10}, TapeFile: 1, Release: func(context.Context) error { return nil }, Compression: choice})
			require.NoError(t, err)
			reporter := startTestReporter(t, runner)
			engine, err := transfer.NewStream(ctx, reporter.onResults, transfer.WithHashPolicy(transfer.HashRead), transfer.SetToDevice(transfer.LinearDevice(true)))
			require.NoError(t, err)
			require.NoError(t, (&copySource{failures: new(mediapkg.ReadFailures), reservations: new(mediapkg.Reservations), runner: runner, session: session, pageSize: 2}).consume(ctx, engine))
			require.NoError(t, reporter.Close())
			require.NoError(t, reporter.err())

			large, small := runnerItem(t, runner, 1).Result, runnerItem(t, runner, 2).Result
			require.Zero(t, large.GetStorage().GetTar().OffsetBytes)
			require.EqualValues(t, *large.StoredSizeBytes, small.GetStorage().GetTar().OffsetBytes, "the members are contiguous")
			require.Greater(t, *small.StoredSizeBytes, small.SizeBytes+1024, "the tar header and trailer count")
			require.Empty(t, small.GetStorage().GetCompression())
			if enabled {
				require.Less(t, *large.StoredSizeBytes, large.SizeBytes, "compressible content occupies less than its size")
				require.Equal(t, "zstd", large.GetStorage().GetCompression())
			} else {
				require.Greater(t, *large.StoredSizeBytes, large.SizeBytes)
				require.Empty(t, large.GetStorage().GetCompression())
			}
			_, err = session.Finalize(ctx, nil)
			require.NoError(t, err)
		})
	}
}

func TestArchiveStagedFilesCarryStoredSize(t *testing.T) {
	// Stage one copy that records a stored size beside one stored as is.
	staged := func(id int64, path string, result *entity.ArchiveCopyResult) *Item {
		return &Item{ID: id, Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: result.SizeBytes,
			TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path}, Result: result}
	}
	hash := make([]byte, 32)
	runner := newItemTestRunner(t,
		staged(1, "a.txt", &entity.ArchiveCopyResult{SizeBytes: 10, StoredSizeBytes: proto.Int64(4), Signature: testSignature(hash, 10)}),
		staged(2, "b.txt", &entity.ArchiveCopyResult{SizeBytes: 6, Signature: testSignature(hash, 6)}),
	)

	// Library publication receives each copy result's stored size unchanged.
	var files []*library.MediaFile
	require.NoError(t, runner.stagedMediaFiles(context.Background(), time.Time{}, func(file *library.MediaFile) error {
		files = append(files, file)
		return nil
	}))
	require.Equal(t, []string{"a.txt", "b.txt"}, []string{files[0].Path, files[1].Path})
	require.Equal(t, proto.Int64(4), files[0].StoredSize)
	require.Nil(t, files[1].StoredSize)
}

func TestArchiveRestartDiscardsProvisionalTarStorage(t *testing.T) {
	// Persist exactly the provisional result a successful member can leave before physical completion.
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	require.NoError(t, os.WriteFile(filepath.Join(exe.Paths().Source, "file"), []byte("content"), 0600))
	job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"file"}})
	waitIndexed(t, exe, job.ID)
	db, err := exe.NewStateDB(ctx, job.ID)
	require.NoError(t, err)
	storage := &entity.StoragePosition{Metadata: (&entity.TarMetadata{TapeFile: 1}).Pack()}
	storage.Order = entity.TarStorageOrder(storage.Metadata.GetTar())
	require.NoError(t, db.Model(&Item{}).Where("id > 0").Updates(map[string]any{
		"status": entity.CopyStatus_COPY_STATUS_STAGED, "media_path": "file",
		"result": &entity.ArchiveCopyResult{SizeBytes: 7, Signature: testSignature(make([]byte, 32), 7), Storage: storage.GetMetadata(), StoredSizeBytes: proto.Int64(1024)},
	}).Error)
	connection, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, connection.Close())

	// Reconstruct the actual runner as startup does; the saved position is not restart publication evidence.
	restarted, err := newRunner(ctx, exe, job)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restarted.Close()) })
	var item Item
	require.NoError(t, restarted.(*jobArchiveRunner).db.First(&item).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
	require.Nil(t, item.Result)
	require.Nil(t, item.MediaID)
	media, _, err := exe.Lib().ListMediaPage(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, media)
}

func TestArchiveCopyPreservesPageAndStagingFailures(t *testing.T) {
	for _, failPage := range []bool{false, true} {
		t.Run(fmt.Sprint(failPage), func(t *testing.T) {
			// A real transfer result reaches the asynchronous STAGED writer while the feeder requests its next page.
			path := filepath.Join(t.TempDir(), "source")
			require.NoError(t, os.WriteFile(path, []byte("content"), 0600))
			runner := newItemTestRunner(t, &Item{ID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING,
				Size: 7, TargetPath: "file", Data: &entity.ArchiveManifestFile{SourcePath: path, FileId: 1}})
			runner.progress = executor.NewMediaOperationProgress(&runner.lock, func() (total, copied executor.Counts) { return total, copied })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = executor.WithJobExecutionSettings(ctx, &entity.JobExecutionSettings{
				ReadBatch: 1, ReadBufferMax: 1, WriteBufferMax: 1, WriteBatchSize: 1, FlushIntervalMs: 100,
				DiskTurnMib: 64, BufferMemoryMib: 512,
			})
			writeEntered, pageReturned := make(chan struct{}), make(chan struct{})
			pageErr, writeErr := errors.New("next page unavailable"), errors.New("staging transaction failed")
			queries, writes := atomic.Int32{}, atomic.Int32{}
			require.NoError(t, runner.db.Callback().Query().Before("gorm:query").Register("test:page-failure", func(tx *gorm.DB) {
				if tx.Statement.Table != "items" || queries.Add(1) != 2 {
					return
				}
				select {
				case <-writeEntered:
				case <-ctx.Done():
					tx.AddError(ctx.Err())
				}
				if failPage {
					tx.AddError(pageErr)
				}
				close(pageReturned)
			}))
			require.NoError(t, runner.db.Callback().Update().Before("gorm:update").Register("test:stage-failure", func(tx *gorm.DB) {
				if tx.Statement.Table != "items" || writes.Add(1) != 1 {
					return
				}
				close(writeEntered)
				select {
				case <-pageReturned:
				case <-ctx.Done():
					tx.AddError(ctx.Err())
				}
				tx.AddError(writeErr)
			}))
			device := &archiveStorageDevice{}
			session, err := mediapkg.NewTarWriteSession(device, mediapkg.TarSessionOptions{
				Media: archiveStorageDescriptor(), Mode: tape.RecordMode{MaximumBytes: 512 << 10}, TapeFile: 1,
				Release: func(context.Context) error { return nil },
			})
			require.NoError(t, err)

			// Drain both independent failures instead of allowing the first page error to hide persistence failure.
			_, fileErr, err := runner.copyArchiveItems(ctx, session)
			require.NoError(t, fileErr, "a persistence failure is not a file's own failure")
			require.NoError(t, ctx.Err())
			require.Equal(t, failPage, errors.Is(err, pageErr))
			require.ErrorIs(t, err, writeErr)
			require.EqualValues(t, 1, writes.Load())

			// A stopped feeder or failed result writer interrupts the stream: its buffered member is
			// never written, and the closing filemark confirms no member.
			result, finalizeErr := session.Finalize(context.Background(), err)
			require.NoError(t, finalizeErr)
			require.NotNil(t, result)
			require.Zero(t, device.writes.Load())
			require.EqualValues(t, 1, device.marks.Load())
			staged := &entity.StoragePosition{Metadata: (&entity.TarMetadata{TapeFile: 1}).Pack()}
			staged.Order = entity.TarStorageOrder(staged.Metadata.GetTar())
			storage, err := result.FinalizeStorage(staged, proto.Int64(1024))
			require.NoError(t, err)
			require.Nil(t, storage)
		})
	}
}

// voidingTarDevice accepts every record and lets the test act while the first member streams.
type voidingTarDevice struct {
	lock    sync.Mutex
	data    []byte
	writes  int
	marks   int
	onWrite func(int)
}

func (d *voidingTarDevice) Write(_ context.Context, data []byte) (tape.RecordResult, error) {
	d.lock.Lock()
	defer d.lock.Unlock()
	d.writes++
	if d.onWrite != nil {
		d.onWrite(d.writes)
	}
	d.data = append(d.data, data...)
	return tape.RecordResult{AcceptedKnown: true, Bytes: len(data)}, nil
}

func (d *voidingTarDevice) Filemarks(context.Context, uint32) error {
	d.lock.Lock()
	defer d.lock.Unlock()
	d.marks++
	return nil
}

func (*voidingTarDevice) Read(context.Context, []byte) (tape.RecordResult, error) {
	return tape.RecordResult{}, errors.New("unexpected fixture READ")
}
func (*voidingTarDevice) Rewind(context.Context) error {
	return errors.New("unexpected fixture REWIND")
}
func (*voidingTarDevice) Space(context.Context, byte, int32) error {
	return errors.New("unexpected fixture SPACE")
}

func TestArchiveTarVoidedMemberFailsTheAttemptAfterANormalFinalize(t *testing.T) {
	// An original whose size changes while it is read voids only its tar member. Finalize still ends the
	// archive normally, and the attempt then reports that file as its failure.
	for name, size := range map[string]int64{"shrinks": 2, "grows": 4<<10 + 1} {
		t.Run(name, func(t *testing.T) { testArchiveTarVoidedMember(t, size) })
	}
}

// SourcesRecorded returns a channel that closes once the next copy of a Job asks for files behind the last
// one. The engine has then recorded the size of every original, so a test can change one between that and
// its read. On a busy host the first records are written before that.
func SourcesRecorded(t *testing.T, exe *executor.Executor, jobID int64) <-chan struct{} {
	t.Helper()
	runner, err := exe.GetJobRunner(t.Context(), jobID)
	require.NoError(t, err)
	db := runner.(*jobArchiveRunner).db
	var last string
	require.NoError(t, db.Model(&Item{}).Select("max(target_path)").Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).Scan(&last).Error)
	recorded, once := make(chan struct{}), sync.Once{}
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:sources-recorded", func(tx *gorm.DB) {
		vars := tx.Statement.Vars
		if tx.Statement.Table == "items" && len(vars) > 1 && vars[0] == entity.CopyStatus_COPY_STATUS_PENDING && vars[1] == last {
			once.Do(func() { close(recorded) })
		}
	}))
	return recorded
}

// testArchiveTarVoidedMember archives three originals, of which the second has size when it is read.
func testArchiveTarVoidedMember(t *testing.T, size int64) {
	ctx := context.Background()
	exe := setupTestExecutor(t, executor.Scripts{})
	sources := map[string][]byte{"a-first": bytes.Repeat([]byte("a"), 24<<20), "b-changes": bytes.Repeat([]byte("b"), 4<<10), "c-last": []byte("c-last")}
	for name, data := range sources {
		require.NoError(t, os.WriteFile(filepath.Join(exe.Paths().Source, name), data, 0o600))
	}
	job := createArchiveJob(t, exe, &archiveTestSource{Base: exe.Paths().Source, Path: []string{"."}})
	waitIndexed(t, exe, job.ID)
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	runner := value.(*jobArchiveRunner)

	// The first member is longer than what the buffers hold, so the second original is not read while the
	// device keeps an early record waiting. Its size changes once the engine has recorded it.
	changed, recorded := filepath.Join(exe.Paths().Source, "b-changes"), SourcesRecorded(t, exe, job.ID)
	device := &voidingTarDevice{onWrite: func(write int) {
		if write == 4 {
			<-recorded
			if err := os.Truncate(changed, size); err != nil {
				t.Error(err)
			}
		}
	}}
	descriptor := &mediapkg.Descriptor{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "VOID01", CreateTime: time.Unix(1, 0),
		Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 512), "")}
	session, err := mediapkg.NewTarWriteSession(device, mediapkg.TarSessionOptions{Media: descriptor,
		Mode: tape.RecordMode{MaximumBytes: 512}, TapeFile: 1, Release: func(context.Context) error { return nil },
		Compression: &mediapkg.Compression{Stream: compression.StreamOptions{Workers: 1, FrameBytes: compression.MinFrameBytes}}})
	require.NoError(t, err)
	target := &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "VOID01", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT}
	finished := make(chan error, 1)
	require.NoError(t, exe.StartJob(ctx, job.ID, entity.JobKind_JOB_KIND_ARCHIVE, func(ctx context.Context, _ executor.Runner) error {
		err := runner.state.Transition(executor.MediaOperationPreparingMedia)
		if err == nil {
			err = runner.archivePreparedMedia(ctx, target, session, nil)
		}
		finished <- err
		return err
	}))
	select {
	case err = <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("Archive did not finish")
	}
	require.Eventually(t, func() bool { return !exe.IsRunning(job.ID) }, 5*time.Second, time.Millisecond)

	// The voided file is the attempt's failure.
	require.ErrorIs(t, err, transfer.ErrSourceRead)
	require.NotErrorIs(t, err, mediapkg.ErrFinalizeUnusable)

	// The archive still ended normally: the other files are published and the Tape file ends with its end
	// blocks, which an interrupted Finalize never writes. The voided member lies between them.
	media, _, err := exe.Lib().ListMediaPage(ctx, nil)
	require.NoError(t, err)
	require.Len(t, media, 1)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media[0].ID, "", 100)
	require.NoError(t, err)
	require.Len(t, positions, 2)
	var items []*Item
	require.NoError(t, runner.db.Order("target_path").Find(&items).Error)
	require.Len(t, items, 3)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, items[1].Status)
	device.lock.Lock()
	defer device.lock.Unlock()
	require.Equal(t, 1, device.marks)
	var walked []string
	complete, err := framedtar.Walk(bytes.NewReader(device.data), nil, func(member *framedtar.WalkedMember) error {
		walked = append(walked, fmt.Sprintf("%s void=%t", member.Header.Name, member.Trailer.Void))
		return nil
	})
	require.NoError(t, err)
	require.True(t, complete)
	require.Equal(t, []string{"a-first void=false", "b-changes void=true", "c-last void=false"}, walked)

	// The attempt is recorded with the published files and the file failure that ended it.
	records := readMediaRecords(t, exe, job.ID)
	require.Len(t, records, 1)
	require.Equal(t, "tape", records[0]["kind"])
	require.Equal(t, "format", records[0]["mode"])
	require.Equal(t, float64(media[0].ID), records[0]["media_id"])
	require.Equal(t, float64(2), records[0]["file_count"])
	require.Contains(t, records[0]["error"], transfer.ErrSourceRead.Error())
}
