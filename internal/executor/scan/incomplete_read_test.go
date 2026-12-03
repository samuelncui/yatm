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

	"github.com/samuelncui/acp/signature"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
)

// stoppedInventory lists its paths, then fails as a lost device would.
type stoppedInventory struct {
	inventoryFixture
	err error
}

func (s *stoppedInventory) WalkInventory(ctx context.Context, yield func(*mediapkg.InventoryEntry) error) error {
	if err := s.inventoryFixture.WalkInventory(ctx, yield); err != nil {
		return err
	}
	return s.err
}

func TestMediaScanListingStoppedByTheDeviceKeepsUnreachedCopiesUnread(t *testing.T) {
	// A listing the device stopped cannot tell a gone copy from one it did not reach: the Scan keeps
	// its result, the copies it did not list stay unread, and applying asks what to do with them.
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

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	run := func() {
		require.NoError(t, r.db.Where("1 = 1").Delete(&Entry{}).Error)
		r.resetCounts()
		finalized := false
		session := &stoppedInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
			finalize: func(context.Context) error { finalized = true; return nil }}, paths: []string{"a.txt"}}, err: syscall.ENODEV}
		require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session))
		require.True(t, finalized, "the Session still confirms the medium before the result counts")
	}
	health := func() map[string]entity.PositionHealth {
		listed, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
		require.NoError(t, err)
		byPath := map[string]entity.PositionHealth{}
		for _, position := range listed {
			byPath[position.Path] = position.HealthStatus
		}
		return byPath
	}
	run()

	// The listing stopped before any content was read, so neither the listed copy nor the others
	// were checked.
	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 4, "the three copies and the listing root that carries the stop")
	for _, row := range rows {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
	}

	// The incomplete result is reported only once the Scan reached it.
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.False(t, progress.Incomplete)
	require.Zero(t, progress.UnreadCount)
	require.NoError(t, r.db.Model(&executor.JobRecord{}).Where("id = 1").Update("checkpoint", entity.JobStatus_JOB_STATUS_READY).Error)
	progress, err = (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.True(t, progress.Incomplete)
	require.EqualValues(t, 3, progress.UnreadCount)
	require.Zero(t, progress.RemovedCount, "no copy is gone")

	// The unread copies need a choice; no copy vanished, so that choice is refused.
	for _, test := range []struct {
		req   *entity.ApplyScanJobRequest
		valid bool
	}{
		{&entity.ApplyScanJobRequest{}, false},
		{&entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP}, true},
		{&entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE}, true},
		{&entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP,
			Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE}, false},
		{&entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice(9)}, false},
	} {
		_, _, err := r.applyPlan(ctx, test.req)
		if test.valid {
			require.NoError(t, err, test.req)
			continue
		}
		require.ErrorIs(t, err, executor.ErrInvalidRequest, test.req)
	}

	// Keeping them leaves their copies as they were.
	applyResult(t, r, &config, &entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP})
	healthy := entity.PositionHealth_POSITION_HEALTH_HEALTHY
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": healthy, "c.txt": healthy}, health())

	// Marking them unreadable marks every copy the read did not reach.
	run()
	applyResult(t, r, &config, &entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE})
	unreadable := entity.PositionHealth_POSITION_HEALTH_UNREADABLE
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": unreadable, "b.txt": unreadable, "c.txt": unreadable}, health())
}

func TestMediaScanReadStoppedByTheDeviceMarksOnlyUnreachedCopies(t *testing.T) {
	// The copies the read checked before the device stopped it keep their findings; marking the
	// unread ones unreadable leaves them alone.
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
	require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session))

	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	require.Len(t, rows, 4, "the three copies and the listing root that carries the stop")
	require.Equal(t, ".", rows[0].Path)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, rows[1].MatchedChange)
	for _, row := range append([]*Entry{rows[0]}, rows[2:]...) {
		require.True(t, unreadResult(row.MatchedChange, row.MatchedFinding), row.Path)
	}
	applyResult(t, r, &config, &entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_MARK_UNREADABLE})
	listed, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	health := map[string]entity.PositionHealth{}
	for _, position := range listed {
		health[position.Path] = position.HealthStatus
	}
	healthy, unreadable := entity.PositionHealth_POSITION_HEALTH_HEALTHY, entity.PositionHealth_POSITION_HEALTH_UNREADABLE
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": healthy, "b.txt": unreadable, "c.txt": unreadable}, health)
}

func TestMediaScanUnreadChoiceNeedsARecordedMedium(t *testing.T) {
	// A medium without a record has no copies to keep or mark, so it offers no unread choice.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	writeScanFile(t, volume.Root, "a.txt", []byte("a"), 0o644, time.Unix(10, 0))
	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = &entity.ScanMedia{Identity: media.Identity, Profile: media.Profile}
	require.NoError(t, r.db.Model(&config).Update("media", config.Media).Error)
	session := &stoppedInventory{inventoryFixture: inventoryFixture{checkSession: checkSession{root: volume.Root, media: media,
		finalize: func(context.Context) error { return nil }}, paths: []string{"a.txt"}}, err: syscall.ENODEV}
	require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session))

	_, _, err = r.applyPlan(ctx, &entity.ApplyScanJobRequest{})
	require.NoError(t, err)
	_, _, err = r.applyPlan(ctx, &entity.ApplyScanJobRequest{Unread: entity.ScanUnreadChoice_SCAN_UNREAD_CHOICE_KEEP})
	require.ErrorIs(t, err, executor.ErrInvalidRequest)
}

func TestIncompleteReadKeepsOnlyDeviceStops(t *testing.T) {
	// A device error or the read failure limit keeps the result; cancellation and other errors fail
	// the Scan.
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
		{ctx, executor.ErrReadFailureLimit, true},
		{ctx, mediapkg.ErrReadUnavailable, true},
		{ctx, context.Canceled, false},
		{canceled, syscall.ENODEV, false},
		{ctx, os.ErrPermission, false},
		{ctx, errors.New("saving read results failed"), false},
	} {
		require.Equal(t, test.keep, keepsIncompleteRead(test.ctx, test.err), "%v", test.err)
	}
}

func TestUnreadChoiceCoversOnlyRecordedCopies(t *testing.T) {
	// A read that stopped among files the record does not hold is still incomplete, but nothing
	// recorded is left unread, so the result offers no unread choice. A recorded copy the read did
	// not reach does.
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
			require.Equal(t, test.unreadOf, kindsOf(counted).unread)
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
