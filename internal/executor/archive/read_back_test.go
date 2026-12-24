package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// fakeReadBack is a sequential read Session, as the engine requires of content sources, whose files hold their own path
// as content unless the test gives them other content or a read error. opened lists the files the
// read-back entered, in order.
type fakeReadBack struct {
	mediapkg.MountedFiles
	mediapkg.RandomAccessOrder
	content     map[string][]byte
	errs        map[string]error
	sourceErrs  map[string]error
	openErrs    map[string]error
	opened      []string
	finalizeErr error
	finalized   bool
}

func (f *fakeReadBack) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
}
func (f *fakeReadBack) Media() *mediapkg.Descriptor { return &mediapkg.Descriptor{} }

func (f *fakeReadBack) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	if err := f.sourceErrs[request.Path]; err != nil {
		return mediapkg.SourceRef{}, err
	}
	content, ok := f.content[request.Path]
	if !ok {
		content = []byte(request.Path)
	}
	return mediapkg.SourceRef{Content: fakeContent{session: f, path: request.Path, content: content, err: f.errs[request.Path]}}, nil
}

func (f *fakeReadBack) Finalize(context.Context, error) (mediapkg.FinalInventory, error) {
	f.finalized = true
	return nil, f.finalizeErr
}

type fakeContent struct {
	session *fakeReadBack
	path    string
	content []byte
	err     error
}

func (c fakeContent) Open(context.Context) (fs.File, error) {
	c.session.opened = append(c.session.opened, c.path)
	// An open failure that is not settled for the member ends the Session, as a lost device does.
	if err := c.session.openErrs[c.path]; err != nil {
		return nil, err
	}
	err := c.err
	if err != nil {
		// A failed file leaves the Session usable, as a tar member's failure does, so the engine goes on.
		err = fmt.Errorf("%w, %w", transfer.ErrMemberSettled, err)
	}
	return &fakeFile{reader: bytes.NewReader(c.content), err: err}, nil
}

// fakeFile hides the reader's WriteTo, so a copy reads through Read and sees the error.
type fakeFile struct {
	reader *bytes.Reader
	err    error
}

func (f *fakeFile) Read(p []byte) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return f.reader.Read(p)
}
func (f *fakeFile) Stat() (fs.FileInfo, error) { return fakeInfo{size: f.reader.Size()}, nil }
func (f *fakeFile) Close() error               { return nil }

var _ io.Reader = (*fakeFile)(nil)

func newReadBackTestRunner(t *testing.T, paths ...string) *jobArchiveRunner {
	t.Helper()
	items := make([]*Item, 0, len(paths))
	for index, path := range paths {
		sum := sha256.Sum256([]byte(path))
		items = append(items, &Item{
			ID: int64(index + 1), Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: int64(len(path)),
			TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
			Result: &entity.ArchiveCopyResult{SizeBytes: int64(len(path)), Signature: testSignature(sum[:], int64(len(path)))},
		})
	}
	return newItemTestRunner(t, items...)
}

func stagedPaths(t *testing.T, runner *jobArchiveRunner) []string {
	t.Helper()
	var items []*Item
	require.NoError(t, runner.db.Where("status = ?", entity.CopyStatus_COPY_STATUS_STAGED).Order("media_path").Find(&items).Error)
	paths := make([]string, 0, len(items))
	for _, item := range items {
		paths = append(paths, item.MediaPath)
	}
	return paths
}

func TestReadBackKeepsOnlyMatchingFiles(t *testing.T) {
	ctx := context.Background()
	runner := newReadBackTestRunner(t, "a.txt", "b.txt", "c.txt", "d.txt")
	readBack := &fakeReadBack{
		content: map[string][]byte{"b.txt": []byte("other")},
		errs:    map[string]error{"c.txt": syscall.EIO},
	}

	// A different content and an unreadable file return to pending; the rest stay checked.
	checked, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorContains(t, err, "did not confirm 2 written files")
	require.False(t, checked.IsZero())
	require.True(t, readBack.finalized)
	require.Equal(t, []string{"a.txt", "d.txt"}, stagedPaths(t, runner))
}

func TestReadBackStopsAtTheReadFailureLimit(t *testing.T) {
	ctx := context.Background()
	paths := []string{"00.txt"}
	errs := map[string]error{}
	for index := 1; index <= mediapkg.ReadFailureLimit+2; index++ {
		path := fmt.Sprintf("%02d.txt", index)
		paths = append(paths, path)
		errs[path] = fmt.Errorf("read failed: %w", syscall.EIO)
	}
	runner := newReadBackTestRunner(t, paths...)
	readBack := &fakeReadBack{errs: errs}

	// The limit stops the read-back like any other read: the file that reaches it and the files before
	// it were read, and the files after it return to pending.
	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	require.GreaterOrEqual(t, len(readBack.opened), mediapkg.ReadFailureLimit+1)
	require.Equal(t, []string{"00.txt"}, stagedPaths(t, runner))
}

func TestReadBackDecodeFailureNeitherCountsNorResetsTheRun(t *testing.T) {
	ctx := context.Background()
	paths := []string{"00.txt"}
	errs := map[string]error{}
	for index := 1; index <= 13; index++ {
		path := fmt.Sprintf("%02d.txt", index)
		paths = append(paths, path)
		errs[path] = fmt.Errorf("read failed: %w", syscall.EIO)
	}
	errs["07.txt"] = transfer.ErrEncodedContent
	runner := newReadBackTestRunner(t, paths...)
	readBack := &fakeReadBack{errs: errs}

	// Six I/O failures, a copy that does not decode and six more are twelve in a row: the decode
	// failure shows damage on the Media, not a read that delivered bytes, so it does not break the run.
	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorIs(t, err, mediapkg.ErrReadFailureLimit)
	require.Equal(t, []string{"00.txt"}, stagedPaths(t, runner))
}

func TestReadBackStopsWhenTheDeviceIsGone(t *testing.T) {
	ctx := context.Background()
	paths := []string{"a.txt", "b.txt"}
	for index := 0; index < 20; index++ {
		paths = append(paths, fmt.Sprintf("c%02d.txt", index))
	}
	runner := newReadBackTestRunner(t, paths...)
	readBack := &fakeReadBack{errs: map[string]error{"b.txt": syscall.ENODEV}}

	// The lost device's file is not kept, and no file is kept without being read.
	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorIs(t, err, syscall.ENODEV)
	require.Equal(t, []string{"a.txt", "b.txt"}, readBack.opened[:2])
	require.Equal(t, "a.txt", stagedPaths(t, runner)[0])
	require.NotContains(t, stagedPaths(t, runner), "b.txt")
	for _, path := range stagedPaths(t, runner) {
		require.Contains(t, readBack.opened, path, "a file that was never read is not kept")
	}
}

func TestReadBackWarnsOnceForFilesTheEngineNeverStarted(t *testing.T) {
	ctx := context.Background()
	var paths []string
	for index := 0; index < 40; index++ {
		paths = append(paths, fmt.Sprintf("%02d.txt", index))
	}
	runner := newReadBackTestRunner(t, paths...)
	logger, hook := test.NewNullLogger()
	runner.logger = logger
	// One page holds every file; opening the second one shows the lost device.
	readBack := &fakeReadBack{openErrs: map[string]error{"01.txt": syscall.ENODEV}}

	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorIs(t, err, syscall.ENODEV)
	require.Less(t, len(readBack.opened), len(paths), "the engine must skip files after the lost device")
	var unconfirmed []string
	summaries := 0
	for _, entry := range hook.AllEntries() {
		if entry.Level != logrus.WarnLevel {
			continue
		}
		if strings.Contains(entry.Message, "did not confirm") {
			unconfirmed = append(unconfirmed, entry.Message)
		}
		if strings.Contains(entry.Message, "were not read") {
			summaries++
		}
	}
	// Only the file that showed the lost device has a warning of its own; the skipped ones share one line.
	require.Len(t, unconfirmed, 1)
	require.Contains(t, unconfirmed[0], "01.txt")
	require.Equal(t, 1, summaries)
}

func TestReadBackHardStopReturnsEveryStagedFile(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	// The decision comes from the engine's hard stop, whatever the result counts say.
	require.ErrorContains(t, (&readBack{hardStopped: closed}).resetUnread(), "hard stop")
	// Without a hard stop and without a stop cause nothing is reset, so no database is needed.
	require.NoError(t, (&readBack{hardStopped: make(chan struct{})}).resetUnread())
}

func TestReadBackFinalizeFailureKeepsNothing(t *testing.T) {
	ctx := context.Background()
	runner := newReadBackTestRunner(t, "a.txt", "b.txt")
	readBack := &fakeReadBack{finalizeErr: errors.New("the disc changed")}

	// A failed presence check means the files read may not have come from this Media.
	checked, err := runner.readBackStaged(withJobSettings(ctx), ctx, readBack)
	require.ErrorContains(t, err, "the disc changed")
	require.True(t, checked.IsZero())
	require.Empty(t, stagedPaths(t, runner))
}

func TestReadBackCancellationReturnsUnreadFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runner := newReadBackTestRunner(t, "a.txt", "b.txt")
	readBack := &fakeReadBack{}

	// Nothing is read after cancellation, so nothing is kept, but the Session is still finalized.
	_, err := runner.readBackStaged(withJobSettings(ctx), context.Background(), readBack)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, readBack.opened)
	require.True(t, readBack.finalized)
	require.Empty(t, stagedPaths(t, runner))
}

// cancellingContent cancels the read-back after its first chunk and counts the reads it serves.
type cancellingContent struct {
	session *fakeReadBack
	path    string
	cancel  context.CancelFunc
	reads   *int
}

func (c cancellingContent) Open(context.Context) (fs.File, error) {
	c.session.opened = append(c.session.opened, c.path)
	return &cancellingFile{content: c}, nil
}

type cancellingFile struct{ content cancellingContent }

func (f *cancellingFile) Read(p []byte) (int, error) {
	*f.content.reads++
	f.content.cancel()
	return len(p), nil
}
func (f *cancellingFile) Stat() (fs.FileInfo, error) { return fakeInfo{size: 1 << 40}, nil }
func (f *cancellingFile) Close() error               { return nil }

type cancellingReadBack struct {
	fakeReadBack
	cancel context.CancelFunc
	reads  *int
}

func (c *cancellingReadBack) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	return mediapkg.SourceRef{Content: cancellingContent{session: &c.fakeReadBack, path: request.Path, cancel: c.cancel, reads: c.reads}}, nil
}

func TestReadBackStopsInsideAFileWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := newReadBackTestRunner(t, "a.txt", "b.txt")
	var reads int
	readBack := &cancellingReadBack{cancel: cancel, reads: &reads}

	// The file never ends, so only the cancel can stop copying it.
	_, err := runner.readBackStaged(withJobSettings(ctx), context.Background(), readBack)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reads)
	require.Equal(t, []string{"a.txt"}, readBack.opened)
	require.Empty(t, stagedPaths(t, runner))
}

// withJobSettings gives the read-back the pipeline limits an attempt runs with.
func withJobSettings(ctx context.Context) context.Context { return withReadBatch(ctx, 256) }

func withReadBatch(ctx context.Context, readBatch int32) context.Context {
	return executor.WithJobExecutionSettings(ctx, &entity.JobExecutionSettings{
		ReadBatch: readBatch, ReadBufferMax: 4096, WriteBufferMax: 4096, WriteBatchSize: 256, FlushIntervalMs: 100,
		DiskTurnMib: 64, BufferMemoryMib: 512,
	})
}

// fakeInfo is the file facts the engine reads from a content source.
type fakeInfo struct{ size int64 }

func (i fakeInfo) Name() string       { return "file" }
func (i fakeInfo) Size() int64        { return i.size }
func (i fakeInfo) Mode() fs.FileMode  { return 0o644 }
func (i fakeInfo) ModTime() time.Time { return time.Unix(1, 0) }
func (i fakeInfo) IsDir() bool        { return false }
func (i fakeInfo) Sys() any           { return nil }
