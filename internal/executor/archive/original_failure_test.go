package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// publishOriginals publishes the named originals of one Location and returns its root and their Files.
func publishOriginals(t *testing.T, exe *executor.Executor, names ...string) (string, []*library.File) {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(exe.Paths().Source, "originals")
	require.NoError(t, os.Mkdir(root, 0o755))
	root, err := exe.LocationRoot(root)
	require.NoError(t, err)
	source := &library.Location{Name: "originals", RootPath: root, ExecutorID: "local"}
	require.NoError(t, exe.Lib().CreateLocation(ctx, source))
	_, err = exe.Lib().PublishAnalyzed(ctx, source.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		for _, name := range names {
			filename := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filename, []byte("content of "+name), 0o644); err != nil {
				return err
			}
			info, err := os.Stat(filename)
			if err != nil {
				return err
			}
			if err := yield(&library.ObservedEntry{Path: name, Size: info.Size(), Mode: uint32(info.Mode()), MtimeNS: info.ModTime().UnixNano()}); err != nil {
				return err
			}
		}
		return nil
	}, nil, nil)
	require.NoError(t, err)
	rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, len(names))
	require.NoError(t, err)
	require.Len(t, rows, len(names))
	files := make([]*library.File, len(rows))
	for i, row := range rows {
		files[i], err = exe.Lib().GetFile(ctx, row.FileID)
		require.NoError(t, err)
	}
	return root, files
}

// archivedStates returns the manifest's item states by original file name.
func archivedStates(t *testing.T, exe *executor.Executor, id int64) map[string]entity.CopyStatus {
	t.Helper()
	value, err := exe.GetJobRunner(context.Background(), id)
	require.NoError(t, err)
	var items []*Item
	require.NoError(t, value.(*jobArchiveRunner).db.Find(&items).Error)
	states := make(map[string]entity.CopyStatus, len(items))
	for _, item := range items {
		states[filepath.Base(item.Data.SourcePath)] = item.Status
	}
	return states
}

// TestArchiveReportsAnUnreadableOriginal writes the files beside an original that cannot be opened and names
// that one as the reason why the Job still waits for a Media.
func TestArchiveReportsAnUnreadableOriginal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	exe := setupTestExecutor(t, executor.Scripts{})
	root, files := publishOriginals(t, exe, "a.txt", "b.txt", "c.txt")
	job := createTargetJob(t, exe, nil, files...)
	require.NoError(t, os.Chmod(filepath.Join(root, "b.txt"), 0))

	uuid, _ := newTestVolume(t, exe, "unreadable")
	job = writeVolume(t, exe, job.ID, uuid)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Contains(t, job.Error, "b.txt")
	require.Contains(t, job.Error, "permission denied")
	require.Equal(t, map[string]entity.CopyStatus{"a.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED,
		"b.txt": entity.CopyStatus_COPY_STATUS_PENDING, "c.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED}, archivedStates(t, exe, job.ID))
}

// TestArchiveDoesNotBlameTheFilesBehindAStop gives back files that the engine had accepted when the copy
// stopped. None of them failed, so none is a reason beside the stop itself.
func TestArchiveDoesNotBlameTheFilesBehindAStop(t *testing.T) {
	runner := newItemTestRunner(t,
		&Item{ID: 1, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "failed.txt", Data: &entity.ArchiveManifestFile{SourcePath: "/source/failed.txt"}},
		&Item{ID: 2, Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: 4, TargetPath: "behind.txt", Data: &entity.ArchiveManifestFile{SourcePath: "/source/behind.txt"}})
	unread := func(err error) []transfer.Result {
		return []transfer.Result{{Job: &copyItem{runner: runner, item: runnerItem(t, runner, 2)}, Err: err}}
	}
	behind := func(err error) []transfer.Result { return unread(transfer.NotStarted(err)) }
	reporter := startTestReporter(t, runner)
	require.NoError(t, reporter.Close())
	stop := reporter.onResults(nil)
	require.Error(t, stop, "a closed writer stops the copy")
	for _, err := range []error{fmt.Errorf("results callback failed, %w", stop), context.Canceled, transfer.ErrTargetNoSpace} {
		_ = reporter.onResults(behind(err))
		require.NoError(t, reporter.err())
	}
	_ = reporter.onResults(unread(context.Canceled))
	require.NoError(t, reporter.err())
	_ = reporter.onResults(unread(os.ErrNotExist))
	require.ErrorIs(t, reporter.err(), os.ErrNotExist)

	// The Media can turn read-only for a file whose original cannot be read either, and only this file says so.
	both := startTestReporter(t, runner)
	_ = both.onResults([]transfer.Result{{Job: &copyItem{runner: runner, item: runnerItem(t, runner, 1)}, Err: syscall.EIO,
		Targets: []transfer.TargetResult{{Path: "failed.txt", Err: errors.Join(transfer.ErrTargetDropToReadonly, syscall.EROFS)}}}})
	_ = both.onResults(behind(transfer.ErrTargetDropToReadonly))
	require.ErrorIs(t, both.err(), syscall.EIO)
	require.ErrorIs(t, both.err(), transfer.ErrTargetDropToReadonly)
	require.NotContains(t, both.err().Error(), "behind.txt")
	full := startTestReporter(t, runner)
	_ = full.onResults([]transfer.Result{{Job: &copyItem{runner: runner, item: runnerItem(t, runner, 1)}, Err: syscall.EIO,
		Targets: []transfer.TargetResult{{Path: "failed.txt", Err: transfer.ErrTargetNoSpace}}}})
	require.ErrorIs(t, full.err(), syscall.EIO)
	require.ErrorIs(t, full.noSpaceErr, transfer.ErrTargetNoSpace)
	require.NotErrorIs(t, full.noSpaceErr, syscall.EIO, "a full Media is finished as one")

	// A failed endpoint write stops the engine itself, which gives the files behind it back with that
	// failure, in any order with the file that failed.
	write := &fs.PathError{Op: "write", Path: "/dev/tape", Err: syscall.EIO}
	failed := []transfer.Result{{Job: &copyItem{runner: runner, item: runnerItem(t, runner, 1)},
		Targets: []transfer.TargetResult{{Path: "failed.txt", Err: fmt.Errorf("write member failed, %w", write)}}}}
	for _, order := range [][][]transfer.Result{{failed, behind(write)}, {behind(write), failed}} {
		reporter := startTestReporter(t, runner)
		for _, results := range order {
			_ = reporter.onResults(results)
		}
		require.ErrorContains(t, reporter.err(), "failed.txt")
		require.NotContains(t, reporter.err().Error(), "behind.txt")
	}
}

// readOnlySession gives targets on a Tape that turns read-only at the first file, once the last one was asked for.
type readOnlySession struct {
	*endpointWriteSession
	first, last string
	accepted    chan struct{}
}

func (s *readOnlySession) Target(path string, size int64) (mediapkg.TargetRef, error) {
	switch path {
	case s.first:
		return mediapkg.TargetRef{Content: openContent(func(context.Context, transfer.ContentMetadata) (transfer.ContentWriter, error) {
			<-s.accepted
			return nil, &fs.PathError{Op: "write", Path: "/ltfs/" + path, Err: syscall.EROFS}
		}), MediaPath: path}, nil
	case s.last:
		close(s.accepted)
	}
	return s.endpointWriteSession.Target(path, size)
}

type openContent func(context.Context, transfer.ContentMetadata) (transfer.ContentWriter, error)

func (openContent) Position() (*entity.StoragePosition, *int64) { return nil, nil }

func (o openContent) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	return o(ctx, metadata)
}

// TestArchiveNamesOnlyTheFileThatFoundTheMediaReadOnly lets the engine give back the files behind the one that met
// a read-only Tape, usually before that one. The read of a large file is still going on when its write fails.
func TestArchiveNamesOnlyTheFileThatFoundTheMediaReadOnly(t *testing.T) {
	for _, size := range []int64{5, 256 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) { testArchiveReadOnlyMedia(t, size) })
	}
}

func testArchiveReadOnlyMedia(t *testing.T, size int64) {
	root := t.TempDir()
	var items []*Item
	for index, name := range []string{"a.txt", "b.txt", "c.txt"} {
		source := filepath.Join(root, name)
		require.NoError(t, os.WriteFile(source, []byte(name), 0o600))
		require.NoError(t, os.Truncate(source, size))
		items = append(items, &Item{ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_PENDING, Size: size, TargetPath: name,
			Data: &entity.ArchiveManifestFile{SourcePath: source, FileId: 1}})
	}
	runner := newItemTestRunner(t, items...)
	reporter := startTestReporter(t, runner)
	engine, err := transfer.NewStream(t.Context(), reporter.onResults, transfer.WithHashPolicy(transfer.HashRead), transfer.SetToDevice(transfer.LinearDevice(true)))
	require.NoError(t, err)
	session := &readOnlySession{endpointWriteSession: &endpointWriteSession{opened: make(map[string]transfer.ContentMetadata), bytes: make(map[string]*bytes.Buffer)},
		first: "a.txt", last: "c.txt", accepted: make(chan struct{})}
	source := &copySource{failures: &reporter.failures, report: reporter.onResults, reservations: new(mediapkg.Reservations), runner: runner, session: session, pageSize: 1}
	_ = source.consume(t.Context(), engine)
	require.NoError(t, reporter.Close())

	require.ErrorIs(t, reporter.err(), transfer.ErrTargetDropToReadonly)
	require.ErrorContains(t, reporter.err(), "a.txt")
	require.NotContains(t, reporter.err().Error(), "b.txt")
	require.NotContains(t, reporter.err().Error(), "c.txt")
}

// TestArchiveWritesAroundAMissingOriginal deletes an original between preparation and the write, with manifest
// pages that hold everything and pages of one file.
func TestArchiveWritesAroundAMissingOriginal(t *testing.T) {
	for _, page := range []int32{1, 256} {
		t.Run(fmt.Sprint(page), func(t *testing.T) {
			exe := setupTestExecutor(t, executor.Scripts{})
			execution := settingspkg.DefaultJobExecution()
			execution.ReadBatch = page
			_, err := exe.Settings().Job.Save(t.Context(), &entity.JobSettings{Execution: execution})
			require.NoError(t, err)
			root, files := publishOriginals(t, exe, "a.txt", "b/b.txt", "c.txt", "d.txt")
			job := createTargetJob(t, exe, nil, files...)
			require.NoError(t, os.RemoveAll(filepath.Join(root, "b")))

			uuid, _ := newTestVolume(t, exe, "missing")
			job = writeVolume(t, exe, job.ID, uuid)
			require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
			require.Contains(t, job.Error, "b.txt")
			require.Contains(t, job.Error, "no such file")
			require.Equal(t, map[string]entity.CopyStatus{"a.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED, "b.txt": entity.CopyStatus_COPY_STATUS_PENDING,
				"c.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED, "d.txt": entity.CopyStatus_COPY_STATUS_SUBMITTED}, archivedStates(t, exe, job.ID))

			// Once it is back, the same Job archives it.
			require.NoError(t, os.Mkdir(filepath.Join(root, "b"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "b", "b.txt"), []byte("back"), 0o644))
			job = writeVolume(t, exe, job.ID, uuid)
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Status, job.Error)
		})
	}
}

// TestArchiveStopsWithoutItsLocation takes the whole Location away, which fails no file of its own.
func TestArchiveStopsWithoutItsLocation(t *testing.T) {
	exe := setupTestExecutor(t, executor.Scripts{})
	root, files := publishOriginals(t, exe, "a.txt", "b.txt")
	job := createTargetJob(t, exe, nil, files...)
	require.NoError(t, os.Rename(root, root+"-away"))

	uuid, _ := newTestVolume(t, exe, "location")
	job = writeVolume(t, exe, job.ID, uuid)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, job.Status)
	require.Contains(t, job.Error, "stream Archive copy failed")
	require.NotContains(t, job.Error, "Archive file failed")
}

// TestArchiveCountsUnresolvedOriginalsInReadOrder fails originals before the engine opens them. I/O errors
// stop the copy at the read failure limit, like those of originals that fail while they are read.
func TestArchiveCountsUnresolvedOriginalsInReadOrder(t *testing.T) {
	runner := newItemTestRunner(t)
	reporter := startTestReporter(t, runner)
	source := &copySource{failures: &reporter.failures, report: reporter.onResults, runner: runner, reservations: new(mediapkg.Reservations)}
	for i := range mediapkg.ReadFailureLimit {
		item := &copyItem{runner: runner, item: &Item{TargetPath: fmt.Sprintf("%d.txt", i), Data: new(entity.ArchiveManifestFile)}}
		source.unread = &transfer.Result{Job: item, Err: &fs.PathError{Op: "lstat", Path: item.item.TargetPath, Err: syscall.EIO}}
		_, err := source.nextPage(t.Context())
		if i < mediapkg.ReadFailureLimit-1 {
			require.ErrorIs(t, err, io.EOF)
			continue
		}
		require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	}
	require.ErrorContains(t, reporter.err(), "0.txt")
}
