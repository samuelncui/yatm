package archive

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

// discReadBack is a random-access read Session over a directory, as a mounted Disc is: every file
// is read through its native path.
type discReadBack struct {
	mediapkg.MountedFiles
	mediapkg.RandomAccessOrder
	dir        string
	sourceErrs map[string]error
	onSource   func(path string)
	finalized  bool
}

func (d *discReadBack) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessRandom}
}
func (d *discReadBack) Media() *mediapkg.Descriptor { return &mediapkg.Descriptor{} }

func (d *discReadBack) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	if d.onSource != nil {
		d.onSource(request.Path)
	}
	if err := d.sourceErrs[request.Path]; err != nil {
		return mediapkg.SourceRef{}, err
	}
	return mediapkg.SourceRef{Path: filepath.Join(d.dir, request.Path)}, nil
}

func (d *discReadBack) Finalize(context.Context, error) (mediapkg.FinalInventory, error) {
	d.finalized = true
	return nil, nil
}

// plainDiscItem writes a copy stored as is, whose content is its path, and returns its staged row.
func plainDiscItem(t *testing.T, dir string, id int64, path string) *Item {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(path), 0o644))
	sum := sha256.Sum256([]byte(path))
	return &Item{
		ID: id, Status: entity.CopyStatus_COPY_STATUS_STAGED, Size: int64(len(path)),
		TargetPath: path, MediaPath: path, Data: &entity.ArchiveManifestFile{SourcePath: "/source/" + path},
		Result: &entity.ArchiveCopyResult{SizeBytes: int64(len(path)), Signature: testSignature(sum[:], int64(len(path)))},
	}
}

func TestReadBackSourceResolutionFollowsTheReadRules(t *testing.T) {
	paths := []string{"a.txt", "b.txt", "c.txt", "d.txt"}
	for name, test := range map[string]struct {
		err    error
		stop   error
		staged []string
	}{
		// The failed device stops the read-back; the files after it were not read.
		"device lost": {err: fmt.Errorf("lstat failed: %w", syscall.ENODEV), stop: syscall.ENODEV},
		// One file's own failure leaves the others to be read.
		"file failure": {err: fmt.Errorf("lstat failed: %w", syscall.ENOENT), staged: []string{"a.txt", "c.txt", "d.txt"}},
		// A single I/O failure is below the limit.
		"io failure": {err: fmt.Errorf("lstat failed: %w", syscall.EIO), staged: []string{"a.txt", "c.txt", "d.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			var items []*Item
			for index, path := range paths {
				items = append(items, plainDiscItem(t, dir, int64(index+1), path))
			}
			runner := newItemTestRunner(t, items...)
			disc := &discReadBack{dir: dir, sourceErrs: map[string]error{"b.txt": test.err}}

			_, err := runner.readBackStaged(withJobSettings(ctx), ctx, disc)
			require.NotErrorIs(t, err, executor.ErrReadFailureLimit)
			require.NotContains(t, stagedPaths(t, runner), "b.txt")
			if test.stop == nil {
				require.Equal(t, test.staged, stagedPaths(t, runner))
				return
			}
			require.ErrorIs(t, err, test.stop)
			require.NotContains(t, stagedPaths(t, runner), "d.txt", "a file after the lost device was not read")
		})
	}
}

func TestReadBackSourceResolutionIOFailuresReachTheLimit(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	items := []*Item{plainDiscItem(t, dir, 1, "00.txt")}
	sourceErrs := map[string]error{}
	for index := 1; index <= executor.ReadFailureLimit+2; index++ {
		path := fmt.Sprintf("%02d.txt", index)
		items = append(items, plainDiscItem(t, dir, int64(index+1), path))
		sourceErrs[path] = fmt.Errorf("lstat failed: %w", syscall.EIO)
	}
	runner := newItemTestRunner(t, items...)

	_, err := runner.readBackStaged(withJobSettings(ctx), ctx, &discReadBack{dir: dir, sourceErrs: sourceErrs})
	require.ErrorIs(t, err, executor.ErrReadFailureLimit)
	require.Equal(t, []string{"00.txt"}, stagedPaths(t, runner))
}

func TestReadBackKeepsNothingFromAPageACPRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	var items []*Item
	for index, path := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		items = append(items, plainDiscItem(t, dir, int64(index+1), path))
	}
	runner := newItemTestRunner(t, items...)
	// The stop is recorded while the second page is built, after the feed passed its own check.
	disc := &discReadBack{dir: dir, onSource: func(path string) {
		if path == "c.txt" {
			cancel()
		}
	}}

	// ACP rejects the whole second page, whose files never get a result.
	_, err := runner.readBackStaged(withReadBatch(ctx, 2), context.Background(), disc)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, disc.finalized)
	staged := stagedPaths(t, runner)
	require.NotContains(t, staged, "c.txt")
	require.NotContains(t, staged, "d.txt")
}
