package scan

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/acp"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

func TestMediaScanReadPreparationErrorCompletesAsUnreadable(t *testing.T) {
	// Permission errors during ACP preparation do not produce a sink result but remain per-file findings.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "restricted", []byte("content"))
	saveVerifyFile(t, exe, volume, media, "z-readable", []byte("saved"))
	filename := filepath.Join(volume.Root, position.Path)
	require.NoError(t, os.Chmod(filename, 0))
	t.Cleanup(func() { _ = os.Chmod(filename, 0644) })
	opened, err := os.Open(filename)
	if err == nil {
		require.NoError(t, opened.Close())
		t.Skip("current user can read files without permission bits")
	}
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)

	// The result keeps the recorded content and applies only an unreadable observation.
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	stored := readVerifyPosition(t, exe, position)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_UNREADABLE, stored.HealthStatus)
	require.Equal(t, signatureHash(position.Signature), signatureHash(stored.Signature))
	progress, err := (&service{exe: exe}).GetProgress(context.Background(), &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.EqualValues(t, 1, progress.UnreadableCount)
	require.EqualValues(t, 1, progress.MatchedCount)
	require.Zero(t, progress.Progress.TotalFileCount-progress.MatchedCount-progress.UnreadableCount)
}

type sequentialCheckSession struct{ checkSession }

func (*sequentialCheckSession) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
}

// orderedInventorySession lists the files of a directory as a sequential Media inventory does,
// each with the storage order key its path is given.
type orderedInventorySession struct {
	sequentialCheckSession
	orders map[string][]byte
}

func (s *orderedInventorySession) WalkInventory(ctx context.Context, yield func(*mediapkg.InventoryEntry) error) error {
	paths := make([]string, 0, len(s.orders))
	for path := range s.orders {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		info, err := os.Stat(filepath.Join(s.root, path))
		if err != nil {
			return err
		}
		if err := yield(&mediapkg.InventoryEntry{Path: path, Info: info, Storage: &entity.StoragePosition{Order: s.orders[path]}}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// mustWalkInventory lists the session into the manifest and fails unless the whole Media was listed.
func mustWalkInventory(t *testing.T, r *runner, session mediapkg.ReadSession, choose func(*Entry, *mediapkg.InventoryEntry) error) {
	t.Helper()
	skipped, err := r.walkInventory(context.Background(), session, choose)
	require.NoError(t, err)
	require.Empty(t, skipped)
}

func TestMediaScanSequentialManifestCursorUsesStorageOrder(t *testing.T) {
	ctx := context.Background()
	r := newProgressRunner(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	var expected []string
	orders := map[string][]byte{}
	for index := 0; index < batchSize+5; index++ {
		name := fmt.Sprintf("file-%04d", index)
		writeScanFile(t, root, name, nil, 0o644, time.Unix(1, 0))
		orders[name] = make([]byte, 8)
		binary.BigEndian.PutUint64(orders[name], uint64((batchSize+6-index)/2))
		expected = append(expected, name)
	}
	sort.Slice(expected, func(i, j int) bool {
		first, second := binary.BigEndian.Uint64(orders[expected[i]]), binary.BigEndian.Uint64(orders[expected[j]])
		if first != second {
			return first < second
		}
		return expected[i] < expected[j]
	})

	// The walk records each file's storage order, which the sequential read follows page by page.
	config := tapeScanConfig()
	session := &orderedInventorySession{sequentialCheckSession{checkSession{root: root}}, orders}
	mustWalkInventory(t, r, session, chooseMediaRead(config, session))
	stream, err := openTestContentStream(t, ctx, r, config, &Scope{}, session)
	require.NoError(t, err)
	defer func() { _ = stream.writer.Close() }()
	var sources []string
	for {
		batch, err := stream.nextPage(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		for _, item := range batch {
			sources = append(sources, item.Source())
		}
	}
	ordered := make([]string, 0, len(expected))
	for _, name := range expected {
		ordered = append(ordered, filepath.Join(root, name))
	}
	require.Equal(t, ordered, sources)
}

func TestMediaScanCancellationFinalizesWithoutInventingFindings(t *testing.T) {
	// A canceled attempt must release its physical Session while leaving unseen inventory untouched.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	id, _ := createVerifyJob(t, exe, volume)
	value, err := exe.GetJobRunner(context.Background(), id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	finalized := 0
	err = r.readMediaScope(ctx, &config, &Scope{}, &inventoryFixture{checkSession: checkSession{root: volume.Root, media: media, finalize: func(ctx context.Context) error {
		finalized++
		return ctx.Err()
	}}, paths: []string{"file"}})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, finalized)

	// Cancellation is a Job lifecycle event, not a missing or unreadable observation for each remaining file.
	stored := readVerifyPosition(t, exe, position)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
	var entries []Entry
	require.NoError(t, r.db.Find(&entries).Error)
	for _, entry := range entries {
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED, entry.MatchedFinding, entry.Path)
		require.False(t, entry.Published)
	}
}

// sourceFailureSession fails Source for the listed paths, or for every path when fail is nil. A
// sequential one reads like a Tape.
type sourceFailureSession struct {
	inventoryFixture
	err        error
	fail       map[string]bool
	sequential bool
}

func (s *sourceFailureSession) Capabilities() mediapkg.Capabilities {
	if s.sequential {
		return mediapkg.Capabilities{Read: mediapkg.AccessSequential}
	}
	return s.checkSession.Capabilities()
}

func (s *sourceFailureSession) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	if s.fail != nil && !s.fail[request.Path] {
		return s.checkSession.Source(request)
	}
	return mediapkg.SourceRef{}, &os.PathError{Op: "stat", Path: request.Path, Err: s.err}
}

func TestMediaScanDeviceFailureKeepsRemainingEntriesUnchecked(t *testing.T) {
	// A device-level failure is not an independent unreadable observation of every remaining path:
	// the Scan keeps its result, and what the read did not reach stays unread.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	id, _ := createVerifyJob(t, exe, volume)
	value, err := exe.GetJobRunner(context.Background(), id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	err = r.db.First(&config, 1).Error
	require.NoError(t, err)
	config.Media = scanMedia(media)
	finalized := 0
	err = r.readMediaScope(testAttemptContext(context.Background()), &config, &Scope{}, &sourceFailureSession{inventoryFixture: inventoryFixture{
		checkSession: checkSession{root: volume.Root, media: media, finalize: func(context.Context) error { finalized++; return nil }}, paths: []string{"file"}},
		err: syscall.ENODEV})
	require.NoError(t, err)
	require.Equal(t, 1, finalized)

	// Finalization releases resources, but neither Job findings nor Library health are fabricated.
	var entries []Entry
	require.NoError(t, r.db.Find(&entries).Error)
	for _, entry := range entries {
		require.True(t, unreadResult(entry.MatchedChange, entry.MatchedFinding), entry.Path)
	}
	stored := readVerifyPosition(t, exe, position)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
}

func TestByteProgressDoesNotRequireCompletedFile(t *testing.T) {
	progress := executor.NewProgress()
	progress.SetGlobalCopied(100, 1)
	stream := &contentStream{runner: &runner{progress: progress}, processed: 0}
	handler := stream.eventHandler()
	handler(&acp.EventUpdateProgress{Bytes: 50})
	require.EqualValues(t, 150, progress.ToEntity().CopiedBytes)
	require.EqualValues(t, 1, progress.ToEntity().CopiedFileCount)
}
