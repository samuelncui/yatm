package scan

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// stoppedInventory lists its paths, then fails as a lost device would.
type stoppedInventory struct {
	inventoryFixture
	err error
}

func (s *stoppedInventory) WalkInventory(ctx context.Context, content func(read int), yield func(*mediapkg.InventoryEntry) error) error {
	if err := s.inventoryFixture.WalkInventory(ctx, content, yield); err != nil {
		return err
	}
	return s.err
}

// recordedHealth lists the health and health detail of each recorded copy of a Media by path.
func recordedHealth(t *testing.T, exe *executor.Executor, mediaID int64) (map[string]entity.PositionHealth, map[string]*entity.PositionHealthDetail) {
	t.Helper()
	listed, err := exe.Lib().ListMediaFilePositions(context.Background(), mediaID, "", 100)
	require.NoError(t, err)
	health, details := map[string]entity.PositionHealth{}, map[string]*entity.PositionHealthDetail{}
	for _, position := range listed {
		health[position.Path], details[position.Path] = position.HealthStatus, position.HealthDetail
	}
	return health, details
}

func TestMediaScanListingStoppedByTheDeviceLeavesUnreachedCopiesUntouched(t *testing.T) {
	// A listing the device stopped cannot tell a gone copy from one it did not reach: the Scan applies
	// what it read and fails, and the copies it did not reach keep their records and health.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: int64(len(name)), Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
	}
	commitScanPositions(t, exe, media, files...)
	_, before := recordedHealth(t, exe, media.ID)

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	finalized := false
	session := &stoppedInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { finalized = true; return nil }}, paths: []string{"a.txt"}}, err: syscall.ENODEV}
	require.ErrorIs(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session), syscall.ENODEV)
	require.True(t, finalized, "the Session still confirms the medium before the result counts")

	// The listing stopped before any content was read, so neither the listed copy nor the others
	// were checked.
	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 4, "the three copies and the listing root that carries the stop")
	for _, row := range rows {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
	}
	health, after := recordedHealth(t, exe, media.ID)
	healthy := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": healthy, "c.txt": healthy}, health)
	for path, detail := range before {
		require.True(t, proto.Equal(detail, after[path]), path)
	}

	// The checkpoint records the applied result, which reports the incomplete read; before it, the
	// result is not reported.
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.True(t, progress.Incomplete)
	require.EqualValues(t, 3, progress.UnreadCount)
	require.Zero(t, progress.RemovedCount, "no copy is gone")
	require.NoError(t, r.db.Model(&executor.JobRecord{}).Where("id = 1").Update("checkpoint", entity.JobStatus_JOB_STATUS_PREPARING).Error)
	progress, err = (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.False(t, progress.Incomplete)
	require.Zero(t, progress.UnreadCount)
}

func TestMediaScanReadStoppedByTheDeviceLeavesUnreachedCopiesUntouched(t *testing.T) {
	// The copy a cache entry settled before the device stopped the read keeps its finding; the
	// copies the read did not reach are left as they were.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: int64(len(name)), Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
	}
	commitScanPositions(t, exe, media, files...)
	_, before := recordedHealth(t, exe, media.ID)
	// The first copy's valid signature cache entry settles it without a read.
	primeSignatureCache(t, filepath.Join(volume.Root, "a.txt"))
	if _, valid, err := signature.ReadCached(filepath.Join(volume.Root, "a.txt")); err != nil || !valid {
		t.Skip("temporary filesystem does not support signature xattrs")
	}

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	session := &faultInventorySession{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"a.txt", "b.txt", "c.txt"}},
		err: syscall.ENODEV, fail: map[string]bool{"b.txt": true, "c.txt": true}}
	require.ErrorIs(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session), syscall.ENODEV)

	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 4, "the three copies and the listing root that carries the stop")
	require.Equal(t, ".", rows[0].Path)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, rows[1].MatchedChange)
	for _, row := range append([]*Entry{rows[0]}, rows[2:]...) {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
	}
	health, after := recordedHealth(t, exe, media.ID)
	healthy := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": healthy, "c.txt": healthy}, health)
	for _, path := range []string{"b.txt", "c.txt"} {
		require.True(t, proto.Equal(before[path], after[path]), path)
	}
}

func TestMediaScanStoppedBeforeReadingCreatesNoRecord(t *testing.T) {
	// A read of a medium without a record that stopped before it read any file has nothing to record,
	// so the medium gets no record and the Scan's Media record names none.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	writeScanFile(t, volume.Root, "a.txt", []byte("a"), 0o644, time.Unix(10, 0))
	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	_, err := exe.Lib().DeleteMedia(ctx, false, media.ID)
	require.NoError(t, err)
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = &entity.ScanMedia{Identity: media.Identity, Profile: media.Profile, Name: "found"}
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	session := &stoppedInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"a.txt"}}, err: syscall.ENODEV}
	require.ErrorIs(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session), syscall.ENODEV)

	stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, media.Identity)
	require.NoError(t, err)
	require.Nil(t, stored)
	require.Zero(t, config.Media.MediaId)
}

// cancelingInventory lists its paths and then reports the operator's stop, as a listing canceled
// after its last entry does.
type cancelingInventory struct {
	inventoryFixture
	cancel context.CancelFunc
}

func (s *cancelingInventory) WalkInventory(ctx context.Context, content func(read int), yield func(*mediapkg.InventoryEntry) error) error {
	if err := s.inventoryFixture.WalkInventory(ctx, content, yield); err != nil {
		return err
	}
	s.cancel()
	return ctx.Err()
}

func TestMediaScanCancellationAppliesWhatTheReadFound(t *testing.T) {
	// The operator stops a Scan whose listing answered some files from valid cache entries: what it
	// found is applied, what it did not reach is left as it was, and the Job fails with its result.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: int64(len(name)), Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
	}
	commitScanPositions(t, exe, media, files...)
	_, before := recordedHealth(t, exe, media.ID)
	// a.txt is unchanged and b.txt changed, both behind valid cache entries; c.txt changed without
	// one, so only a content read could tell; e.txt is new behind a valid cache entry.
	writeScanFile(t, volume.Root, "b.txt", []byte("b-changed"), 0o644, modified.Add(time.Second))
	writeScanFile(t, volume.Root, "c.txt", []byte("c-changed"), 0o644, modified.Add(time.Second))
	writeScanFile(t, volume.Root, "e.txt", []byte("e"), 0o644, modified)
	for _, name := range []string{"a.txt", "b.txt", "e.txt"} {
		primeSignatureCache(t, filepath.Join(volume.Root, name))
		if _, valid, err := signature.ReadCached(filepath.Join(volume.Root, name)); err != nil || !valid {
			t.Skip("temporary filesystem does not support signature xattrs")
		}
	}

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	attempt, cancel := context.WithCancel(testAttemptContext(ctx))
	defer cancel()
	finalized := false
	session := &cancelingInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { finalized = true; return nil }}, paths: []string{"a.txt", "b.txt", "c.txt", "e.txt"}}, cancel: cancel}
	require.ErrorIs(t, r.readMediaScope(attempt, &config, &Scope{}, session), context.Canceled)
	require.True(t, finalized)

	// The changed copy a cache entry answered is a pending difference with what the read found, the
	// new file is added, and the unread copies, listed or not, keep their records and health.
	health, after := recordedHealth(t, exe, media.ID)
	healthy := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED,
		"c.txt": healthy, "d.txt": healthy, "e.txt": healthy}, health)
	changed := sha256.Sum256([]byte("b-changed"))
	require.Equal(t, changed[:], signatureHash(after["b.txt"].GetObserved().GetSignature()))
	for _, path := range []string{"c.txt", "d.txt"} {
		require.True(t, proto.Equal(before[path], after[path]), path)
	}

	// The Job fails once its attempt ends, keeping the applied result and its incomplete read.
	require.NoError(t, exe.Cancel(id))
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_FAILED)
	job, err := exe.GetJob(ctx, id)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, job.Checkpoint)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.True(t, progress.Incomplete)
	require.EqualValues(t, 2, progress.UnreadCount)
	require.True(t, progress.Progress.TotalKnown, "the applied result's manifest is complete")
	reopened, err := newRunner(ctx, exe, job)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, reopened.Phase())
}

func TestIncompleteReadKeepsStopsAndCancellation(t *testing.T) {
	// A device error, the read failure limit and the operator's stop or server shutdown keep the
	// result; other errors fail the Scan with nothing applied.
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for _, test := range []struct {
		ctx  context.Context
		err  error
		keep bool
	}{
		{ctx, syscall.ENODEV, true},
		{ctx, &os.PathError{Op: "read", Path: "a", Err: syscall.EIO}, true},
		{ctx, mediapkg.ErrReadFailureLimit, true},
		{ctx, mediapkg.ErrReadUnavailable, true},
		{ctx, context.Canceled, true},
		{canceled, syscall.ENODEV, true},
		{canceled, os.ErrPermission, true},
		{ctx, os.ErrPermission, false},
		{ctx, errors.New("saving read results failed"), false},
	} {
		require.Equal(t, test.keep, keepsIncompleteRead(test.ctx, test.err), "%v", test.err)
	}
}

func TestUnreadCountCoversOnlyRecordedCopies(t *testing.T) {
	// A read that stopped among files the record does not hold is still incomplete, but nothing
	// recorded is left unread. A recorded copy the read did not reach is.
	content := sha256.Sum256([]byte("content"))
	signature := testSignature(content[:], 7)
	row := func(path string, position int64, unread bool) *Entry {
		entry := &Entry{Path: path, ObservedSize: 7, ObservedUnread: unread, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 1}}
		if position != 0 {
			entry.MatchedDetail = &entity.ScanMatchedDetail{PositionId: position, Prior: &entity.ObservedEntry{SizeBytes: 7, Mode: 0o644, MtimeNs: 1, Signature: signature}}
		}
		return entry
	}
	for _, test := range []struct {
		name                string
		recorded            bool
		unreached, unreadOf int64
	}{{"new files only", false, 2, 0}, {"a recorded copy among them", true, 3, 1}} {
		t.Run(test.name, func(t *testing.T) {
			r := newProgressRunner(t)
			rows := []*Entry{row("new-1", 0, true), row("new-2", 0, true)}
			if test.recorded {
				rows = append(rows, row("recorded", 1, true))
			}
			for _, entry := range rows {
				require.NoError(t, r.db.Create(entry).Error)
			}
			require.NoError(t, r.compareMedia(context.Background(), &Config{Media: &entity.ScanMedia{MediaId: 1},
				Spec: volumeScanSpec("11111111-1111-1111-1111-111111111111", entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)}, &Scope{Unlisted: true}))
			counted, err := r.countResults(context.Background())
			require.NoError(t, err)
			require.Equal(t, test.unreached, counted.unreached)
			require.Equal(t, test.unreadOf, counted.unread)
			// The counters the work path maintains agree with the recount.
			var maintained resultCounts
			var stored []*Entry
			require.NoError(t, r.db.Find(&stored).Error)
			for _, entry := range stored {
				maintained.add(entry, 1)
			}
			require.Equal(t, counted.unreached, maintained.unreached)
			require.Equal(t, counted.unread, maintained.unread)
		})
	}
}

func TestMediaScanFailedListingNeverRemovesUnlistedCopies(t *testing.T) {
	// A listing that fails for any reason cannot tell a gone copy from one it did not reach.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	var files []*library.MediaFile
	for _, name := range []string{"a.txt", "b.txt"} {
		hash := sha256.Sum256([]byte(name))
		files = append(files, &library.MediaFile{Path: name, Size: int64(len(name)), Mode: 0o644, ModTime: modified, Hash: hash[:]})
		writeScanFile(t, volume.Root, name, []byte(name), 0o644, modified)
	}
	commitScanPositions(t, exe, media, files...)

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	session := &stoppedInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"a.txt"}}, err: os.ErrPermission}
	require.ErrorIs(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session), os.ErrPermission)
	health, _ := recordedHealth(t, exe, media.ID)
	healthy := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": healthy}, health, "a failed listing applies nothing")

	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 3, "the two copies and the listing root that carries the stop")
	for _, row := range rows {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), "%s: %v", row.Path, row.MatchedChange)
	}

	// A directory the listing skipped for an I/O error does not stop it, and it too leaves the copies
	// it did not report unread: the listed file is read and nothing is gone.
	require.NoError(t, r.db.Where("1 = 1").Delete(&Entry{}).Error)
	r.resetCounts()
	skipping := &eventListing{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, events: append(eventFiles("a.txt"), eventDirectories(1)...)}
	require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, skipping))
	rows = nil
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 3, "the skipped directory is an unread entry too")
	requireRead(t, rows[0])
	require.True(t, unreadResult(rows[1].MatchedChange, rows[1].MatchedFinding), rows[1].Path)
	require.Equal(t, "dir-00", rows[2].Path)
}
