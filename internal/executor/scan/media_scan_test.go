package scan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/acp"
	"github.com/samuelncui/acp/signature"
	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func setupVerifyExecutor(t *testing.T) (*executor.Executor, *diskVolume, *library.Media) {
	t.Helper()
	return setupVerifyExecutorWithPreview(t, nil)
}

func setupVerifyExecutorWithPreview(t *testing.T, preview executor.Previewer) (*executor.Executor, *diskVolume, *library.Media) {
	t.Helper()
	// Use only isolated databases and an ordinary initialized mounted-directory fixture.
	root := t.TempDir()
	executorDB, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, libraryDB)
	lib := library.NewWithSettings(libraryDB, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())
	volumes := executortest.New(t)
	volume := newDiskVolume(t, volumes, "disk")
	profile := entity.NewVolumeProfile("", false)
	media, err := lib.CreateMedia(context.Background(), &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME,
		Identity: volume.Identity, Name: "Archive", Profile: profile, CreatedAtNS: time.Now().UnixNano()})
	require.NoError(t, err)
	var scripts executor.Scripts
	volumes.Configure(&scripts)
	exe := executor.New(
		executorDB, lib, settings, nil,
		executor.Paths{Work: filepath.Join(root, "work")},
		scripts, preview,
	)
	volumes.Use(exe)
	libraryPaths.Store(exe, filepath.Join(root, "library.db"))
	require.NoError(t, exe.AutoMigrate())
	return exe, volume, media
}

func saveVerifyFile(t *testing.T, exe *executor.Executor, volume *diskVolume, media *library.Media, name string, data []byte) *library.Position {
	t.Helper()
	hash := sha256.Sum256(data)
	return commitVerifyFile(t, exe, volume, media, name, data, hash[:])
}

// saveUnverifiableFile publishes a copy whose expected content is unknown.
func saveUnverifiableFile(t *testing.T, exe *executor.Executor, volume *diskVolume, media *library.Media, name string, data []byte) *library.Position {
	t.Helper()
	return commitVerifyFile(t, exe, volume, media, name, data, nil)
}

func commitVerifyFile(t *testing.T, exe *executor.Executor, volume *diskVolume, media *library.Media, name string, data, hash []byte) *library.Position {
	t.Helper()
	// Make the catalog checksum an independent baseline for the physical fixture.
	filename := filepath.Join(volume.Root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0755))
	require.NoError(t, os.WriteFile(filename, data, 0644))
	stat, err := os.Stat(filename)
	require.NoError(t, err)
	commitScanPositions(t, exe, media, &library.MediaFile{Path: name, Size: int64(len(data)), Hash: hash,
		Mode: stat.Mode(), ModTime: stat.ModTime(), WriteTime: stat.ModTime()})
	positions, _, err := exe.Lib().ListPositionsPage(context.Background(), media.ID, "", "", 1000)
	require.NoError(t, err)
	for _, position := range positions {
		if position.Path == name {
			return position
		}
	}
	t.Fatalf("committed Position %q is missing", name)
	return nil
}

// readVerifyPosition rereads one committed Position through the Media inventory listing.
func readVerifyPosition(t *testing.T, exe *executor.Executor, position *library.Position) *library.Position {
	t.Helper()
	positions, _, err := exe.Lib().ListPositionsPage(context.Background(), position.MediaID, position.ParentPath, "", 1000)
	require.NoError(t, err)
	for _, stored := range positions {
		if stored.ID == position.ID {
			return stored
		}
	}
	t.Fatalf("Position %d is missing", position.ID)
	return nil
}

// createVerifyJob creates a Media Scan of the Volume that reads every file, paused before its read.
func createVerifyJob(t *testing.T, exe *executor.Executor, volume *diskVolume) (int64, func()) {
	t.Helper()
	return createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ))
}

// libraryPaths holds the Library database file of each executor setupVerifyExecutor made.
var libraryPaths sync.Map

// diskDevices maps the filesystem identity of each made-up disk to its device.
var diskDevices sync.Map

// diskVolume is a made-up disk's Volume: the directory its filesystem's files are in, and its identity.
type diskVolume struct{ Root, Identity string }

// newDiskVolume attaches one made-up disk and describes its files as a Volume.
func newDiskVolume(t testing.TB, volumes *executortest.Volumes, name string) *diskVolume {
	t.Helper()
	device, identity, dir := volumes.Add(t, name, false)
	diskDevices.Store(identity, device)
	return &diskVolume{Root: dir, Identity: identity}
}

// hideDisk makes the disk's identification fail, as when it is unplugged, and returns what plugs it in again.
func hideDisk(t testing.TB, volume *diskVolume) func() {
	t.Helper()
	facts := filepath.Join(filepath.Dir(filepath.Dir(volume.Root)), filepath.Base(filepath.Dir(volume.Root))+".json")
	away := filepath.Join(t.TempDir(), "facts.json")
	require.NoError(t, os.Rename(facts, away))
	return func() { require.NoError(t, os.Rename(away, facts)) }
}

// volumeScanSpec names one mounted Volume as a Media Scan's device.
func volumeScanSpec(uuid string, policy entity.ScanSignaturePolicy) *entity.ScanJobSpec {
	device := "/dev/disk/by-id/ata-unknown"
	if known, ok := diskDevices.Load(uuid); ok {
		device = known.(string)
	}
	return &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device}, SignaturePolicy: policy}
}

// applyScanJob applies a READY Media Scan's result and waits for its attempt to settle.
func applyScanJob(t *testing.T, exe *executor.Executor, id int64, req *entity.ApplyScanJobRequest) *executor.Job {
	t.Helper()
	req.Id = id
	_, err := (&service{exe: exe}).Apply(context.Background(), req)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(id) }, 10*time.Second, 5*time.Millisecond)
	job, err := exe.GetJob(context.Background(), id)
	require.NoError(t, err)
	return job
}

func createPausedScanJob(t *testing.T, exe *executor.Executor, volume *diskVolume, spec *entity.ScanJobSpec) (int64, func()) {
	t.Helper()
	// Hold the Volume so the first attempt queues before reading, for fault injection.
	ctx := context.Background()
	release, acquired := exe.Queue().TryAcquire(devicepkg.VolumeKey(volume.Identity))
	require.True(t, acquired)
	var released sync.Once
	reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: spec})
	require.NoError(t, err)
	t.Cleanup(func() {
		if exe.IsRunning(reply.Job.Id) {
			require.NoError(t, exe.Cancel(reply.Job.Id))
		}
		released.Do(release)
		require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 10*time.Second, time.Millisecond)
	})
	require.Eventually(t, func() bool {
		job, err := exe.GetJob(ctx, reply.Job.Id)
		return err == nil && job.Phase == entity.JobPhase_JOB_PHASE_QUEUED
	}, 10*time.Second, time.Millisecond)
	return reply.Job.Id, func() {
		released.Do(release)
		require.Eventually(t, func() bool { return !exe.IsRunning(reply.Job.Id) }, 15*time.Second, time.Millisecond)
	}
}

func waitVerifyIdle(t *testing.T, exe *executor.Executor, id int64, status entity.JobStatus) {
	t.Helper()
	require.Eventually(t, func() bool { return !exe.IsRunning(id) }, 10*time.Second, 5*time.Millisecond)
	job, err := exe.GetJob(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, status, job.Status, job.Error)
}

func TestMediaScanFindingsNeverRewriteRecordedContent(t *testing.T) {
	// Record ordinary, zero-byte, damaged, likely damaged, vanished, unreadable and unrecorded copies.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	good := saveVerifyFile(t, exe, volume, media, "good", []byte("good"))
	saveVerifyFile(t, exe, volume, media, "empty", nil)
	damaged := saveVerifyFile(t, exe, volume, media, "damaged", []byte("before"))
	likely := saveVerifyFile(t, exe, volume, media, "likely", []byte("stable"))
	missing := saveVerifyFile(t, exe, volume, media, "missing", []byte("gone"))
	unknown := saveUnverifiableFile(t, exe, volume, media, "unknown", []byte("unverified"))
	unreadable := saveVerifyFile(t, exe, volume, media, "unsafe", []byte("safe"))
	require.NoError(t, os.WriteFile(filepath.Join(volume.Root, damaged.Path), []byte("damage"), 0644))
	require.NoError(t, os.Chtimes(filepath.Join(volume.Root, damaged.Path), time.Unix(5, 0), time.Unix(5, 0)))
	likelyFile := filepath.Join(volume.Root, likely.Path)
	require.NoError(t, os.WriteFile(likelyFile, []byte("flip!!"), 0644))
	mtime := time.Unix(0, likely.FileDetail.GetMtimeNs())
	require.NoError(t, os.Chtimes(likelyFile, mtime, mtime))
	require.NoError(t, os.Remove(filepath.Join(volume.Root, missing.Path)))
	require.NoError(t, os.Remove(filepath.Join(volume.Root, unreadable.Path)))
	require.NoError(t, os.Mkdir(filepath.Join(volume.Root, unreadable.Path), 0o755))

	// The read classifies every copy and waits in READY without changing the Library.
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, int64(2), progress.MatchedCount, "good and empty")
	require.Equal(t, int64(2), progress.ChangedCount, "damaged and likely")
	require.Equal(t, int64(1), progress.DamagedCount, "likely damage")
	require.Equal(t, int64(2), progress.RemovedCount, "missing, and unsafe, now a directory")
	require.Equal(t, int64(1), progress.UnverifiableCount, "unknown")
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, progress.MediaKind)
	require.Equal(t, media.ID, progress.MediaId)
	require.Equal(t, media.Identity, progress.MediaIdentity)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, damaged).HealthStatus)

	// Every kind of change a Volume can hold needs the user's choice.
	_, err = (&service{exe: exe}).Apply(ctx, &entity.ApplyScanJobRequest{Id: id, Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
	require.ErrorContains(t, err, "likely_damaged")
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED,
		LikelyDamaged: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)

	// Damage keeps the recorded content; a copy recorded without content records what the read found.
	for _, position := range []*library.Position{damaged, likely} {
		stored := readVerifyPosition(t, exe, position)
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, stored.HealthStatus, position.Path)
		require.Equal(t, position.Signature, stored.Signature, position.Path)
	}
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, readVerifyPosition(t, exe, missing).HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_MISSING, readVerifyPosition(t, exe, unreadable).HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, good).HealthStatus)
	stored := readVerifyPosition(t, exe, unknown)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
	hash := sha256.Sum256([]byte("unverified"))
	require.Equal(t, hash[:], signatureHash(stored.Signature))

	// Result pagination remains stable across several requests and exposes every entry exactly once.
	var entries []*entity.ScanEntry
	var after string
	for {
		reply, err := (&service{exe: exe}).ListEntries(ctx, &entity.ListScanJobEntriesRequest{Id: id, Limit: 2, Cursor: after, IncludeTotal: true})
		require.NoError(t, err)
		require.Equal(t, int64(7), reply.GetTotalEntryCount())
		entries = append(entries, reply.Entries...)
		if !reply.HasMore {
			break
		}
		after = strconv.FormatInt(reply.Entries[len(reply.Entries)-1].Id, 10)
	}
	require.Len(t, entries, 7)
	byPath := make(map[string]*entity.ScanEntry, len(entries))
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	actual := sha256.Sum256([]byte("damage"))
	require.Equal(t, testSignature(actual[:], int64(len("damage"))), byPath[damaged.Path].Signature)
	require.Equal(t, damaged.Signature, byPath[damaged.Path].Before.Signature)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, byPath[likely.Path].Finding)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_REMOVED, byPath[missing.Path].Change)
}

func TestMediaChangeComparesContentAlone(t *testing.T) {
	// Mode and mtime never make a change on their own; without both signatures only size and mtime
	// stand in for the content.
	recorded := &entity.ObservedEntry{SizeBytes: 4, Mode: 0o644, MtimeNs: 10, Signature: []byte("same")}
	for _, test := range []struct {
		name    string
		row     Entry
		change  entity.ScanChange
		finding entity.ScanFinding
	}{
		{"read equal content", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 10, CheckedAtNs: 1}, ObservedSignature: []byte("same")},
			entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_MATCH},
		{"equal content under another mode and mtime", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o600, MtimeNs: 20, CheckedAtNs: 1}, ObservedSignature: []byte("same")},
			entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_MATCH},
		{"equal content from a cache entry", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 20}, ObservedSignature: []byte("same")},
			entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED},
		{"other content behind an equal size and mtime", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o600, MtimeNs: 10, CheckedAtNs: 1}, ObservedSignature: []byte("diff")},
			entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_MISMATCH},
		{"other content with another mtime", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 20, CheckedAtNs: 1}, ObservedSignature: []byte("diff")},
			entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_NOT_CHECKED},
		{"unknown content under another mode", Entry{ObservedSize: 4, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o600, MtimeNs: 10}},
			entity.ScanChange_SCAN_CHANGE_UNCHANGED, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE},
		{"unknown content with another size", Entry{ObservedSize: 5, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 10}},
			entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE},
	} {
		t.Run(test.name, func(t *testing.T) {
			row := test.row
			row.MatchedDetail = &entity.ScanMatchedDetail{Prior: recorded}
			change, finding := mediaChange(&row)
			require.Equal(t, test.change, change)
			require.Equal(t, test.finding, finding)
		})
	}
}

func TestMediaScanRecordsTheModeAndMtimeOfUnchangedCopies(t *testing.T) {
	// A copy whose content is unchanged takes its current mode and mtime when the result is
	// applied, with no choice, and stays healthy.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	touched := saveVerifyFile(t, exe, volume, media, "touched", []byte("touched"))
	filename := filepath.Join(volume.Root, touched.Path)
	require.NoError(t, os.Chmod(filename, 0o600))
	mtime := time.Unix(0, touched.FileDetail.GetMtimeNs()).Add(time.Hour)
	require.NoError(t, os.Chtimes(filename, mtime, mtime))

	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, int64(1), progress.UnchangedCount)
	require.Equal(t, int64(1), progress.MatchedCount)
	require.Zero(t, progress.ChangedCount)
	require.Equal(t, touched.FileDetail.GetMtimeNs(), readVerifyPosition(t, exe, touched).FileDetail.GetMtimeNs(), "the read changes nothing")

	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	stored := readVerifyPosition(t, exe, touched)
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.Equal(t, uint32(info.Mode()), stored.FileDetail.GetMode())
	require.Equal(t, mtime.UnixNano(), stored.FileDetail.GetMtimeNs())
	require.Equal(t, touched.Signature, stored.Signature)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, stored.HealthStatus)
}

func TestMediaScanForcedReadIgnoresValidSignatureCache(t *testing.T) {
	// Prime the disposable ACP cache using the original bytes and metadata.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "cached", []byte("before"))
	filename := filepath.Join(volume.Root, position.Path)
	primeSignatureCache(t, filename)
	_, valid, err := signature.ReadCached(filename)
	require.NoError(t, err)
	if !valid {
		t.Skip("temporary filesystem does not support signature xattrs")
	}

	// Keep cache-key metadata unchanged while replacing the real bytes.
	require.NoError(t, os.WriteFile(filename, []byte("change"), 0644))
	require.NoError(t, os.Chtimes(filename, time.Unix(0, position.FileDetail.GetMtimeNs()), time.Unix(0, position.FileDetail.GetMtimeNs())))
	_, valid, err = signature.ReadCached(filename)
	require.NoError(t, err)
	require.True(t, valid)
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{LikelyDamaged: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, readVerifyPosition(t, exe, position).HealthStatus)

	// A forced read refreshes the cache entry with the content it read.
	entry, valid, err := signature.ReadCached(filename)
	require.NoError(t, err)
	require.True(t, valid)
	changed := sha256.Sum256([]byte("change"))
	require.Equal(t, changed[:], entry.SHA256)
}

// cachePrimingItem is one targetless file whose outcome the results callback records.
type cachePrimingItem struct {
	filename string
	source   *cachePrimingSource
}

func (i *cachePrimingItem) Source() string    { return i.filename }
func (i *cachePrimingItem) Targets() []string { return nil }

type cachePrimingSource struct {
	filename string
	failure  error
}

// primeSignatureCache hashes one file through ACP so a later run can reuse the stored value.
func primeSignatureCache(t *testing.T, filename string) {
	t.Helper()
	source := &cachePrimingSource{filename: filename}
	item := &cachePrimingItem{filename: filename, source: source}
	engine, err := acp.NewStream(context.Background(), func(results []acp.Result) error {
		for _, result := range results {
			if result.Err != nil {
				source.failure = result.Err
			}
		}
		return nil
	}, acp.WithHashPolicy(acp.HashReadRefresh))
	require.NoError(t, err)
	require.NoError(t, engine.Submit(item))
	require.NoError(t, engine.Close())
	require.NoError(t, engine.Wait())
	require.NoError(t, source.failure)
}

type checkSession struct {
	mediapkg.MountedFiles
	mediapkg.RandomAccessOrder
	root     string
	media    *library.Media
	finalize func(context.Context) error
}

// checkSession behaves like a Volume: random reads and a signature cache.
func (*checkSession) Capabilities() mediapkg.Capabilities {
	return mediapkg.Capabilities{Read: mediapkg.AccessRandom, Mutable: true, SignatureCache: true}
}
func (s *checkSession) Media() *mediapkg.Descriptor {
	if s.media == nil {
		return nil
	}
	return &mediapkg.Descriptor{
		ID:            s.media.ID,
		Kind:          s.media.Kind,
		Identity:      s.media.Identity,
		Name:          s.media.Name,
		Profile:       s.media.Profile,
		CreateTime:    time.Unix(0, s.media.CreatedAtNS),
		CapacityBytes: s.media.CapacityBytes,
		WrittenBytes:  s.media.WrittenBytes,
	}
}
func (s *checkSession) Source(request mediapkg.ReadRequest) (mediapkg.SourceRef, error) {
	name := request.Path
	filename, err := mediapkg.ResolveSourcePath(s.root, name)
	return mediapkg.SourceRef{Path: filename}, err
}
func (s *checkSession) WalkInventory(ctx context.Context, yield func(*mediapkg.InventoryEntry) error) error {
	return mediapkg.MountedFiles{Root: s.root}.WalkInventory(ctx, yield)
}
func (s *checkSession) Finalize(ctx context.Context, _ error) (mediapkg.FinalInventory, error) {
	if s.finalize == nil {
		return nil, nil
	}
	return nil, s.finalize(ctx)
}

func TestMediaScanUnavailableMediaLeavesTheLibraryUnchanged(t *testing.T) {
	// The mounted Volume becomes inaccessible before the queued read.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	id, run := createVerifyJob(t, exe, volume)
	away := filepath.Join(t.TempDir(), "away")
	require.NoError(t, os.Rename(volume.Root, away))
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_FAILED)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, position).HealthStatus)

	// A Scan that failed to mount its disk has no result to apply, even once the same disk can be
	// mounted again.
	require.NoError(t, os.Rename(away, volume.Root))
	_, err := (&service{exe: exe}).Apply(context.Background(), &entity.ApplyScanJobRequest{Id: id})
	require.ErrorContains(t, err, "cannot start from status JOB_STATUS_FAILED")
	fresh, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, fresh, entity.JobStatus_JOB_STATUS_READY)
	applyScanJob(t, exe, fresh, &entity.ApplyScanJobRequest{})
	waitVerifyIdle(t, exe, fresh, entity.JobStatus_JOB_STATUS_COMPLETED)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, position).HealthStatus)
}

func TestMediaScanFinalizeFailureLeavesNoResult(t *testing.T) {
	// The final physical identity check fails after a good file has been read.
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	id, _ := createVerifyJob(t, exe, volume)
	value, err := exe.GetJobRunner(context.Background(), id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = &entity.ScanMedia{MediaId: media.ID, Identity: media.Identity, Profile: media.Profile}
	finalized := 0
	err = r.readMediaScope(testAttemptContext(context.Background()), &config, &Scope{}, &inventoryFixture{
		checkSession: checkSession{root: volume.Root, media: media, finalize: func(context.Context) error {
			finalized++
			return errors.New("identity changed")
		}}, paths: []string{"file"}})
	require.ErrorContains(t, err, "identity changed")
	require.Equal(t, 1, finalized)

	// The observation stays a diagnostic: the Library keeps the copy as it was.
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, readVerifyPosition(t, exe, position).HealthStatus)
	var entry Entry
	require.NoError(t, r.db.Where("path = ?", "file").First(&entry).Error)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, entry.MatchedFinding)
	require.False(t, entry.Published)
}

func TestMediaScanComparesMultiplePages(t *testing.T) {
	// A medium larger than one batch is matched with its record page by page.
	exe, volume, media := setupVerifyExecutor(t)
	for index := 0; index < batchSize+5; index++ {
		saveVerifyFile(t, exe, volume, media, fmt.Sprintf("file-%04d", index), []byte(strconv.Itoa(index)))
	}
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	page, err := (&service{exe: exe}).ListEntries(context.Background(), &entity.ListScanJobEntriesRequest{Id: id, Limit: 2, IncludeTotal: true})
	require.NoError(t, err)
	require.Equal(t, int64(batchSize+5), page.GetTotalEntryCount())
	require.Len(t, page.Entries, 2)
	require.True(t, page.HasMore)
	progress, err := (&service{exe: exe}).GetProgress(context.Background(), &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, int64(batchSize+5), progress.MatchedCount)
}

func TestMediaScanApplySetsAsideEntriesTheLibraryRefuses(t *testing.T) {
	// An entry the Library would refuse, here an addition at a path another copy now holds and one
	// with an invalid path, is left out and logged; the rest of the result is applied.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	for _, name := range []string{"conflict", "fine", "bad"} {
		require.NoError(t, os.WriteFile(filepath.Join(volume.Root, name), []byte(name), 0644))
	}
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	require.NoError(t, r.db.Model(&Entry{}).Where("path = ?", "bad").Update("path", "../escape").Error)
	// Another copy takes the path after the read.
	held := saveVerifyFile(t, exe, volume, media, "conflict", []byte("held by another copy"))
	hook := logrustest.NewLocal(r.logger)

	completed := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, completed.Status, completed.Error)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	var paths []string
	for _, position := range positions {
		paths = append(paths, position.Path)
		if position.Path == "conflict" {
			require.Equal(t, held.ID, position.ID, "the copy that holds the path keeps it")
		}
	}
	require.ElementsMatch(t, []string{"file", "conflict", "fine"}, paths)

	reasons, summary := map[string]string{}, -1
	for _, entry := range hook.AllEntries() {
		switch entry.Message {
		case "Scan result entry not applied":
			reasons[entry.Data["path"].(string)] = fmt.Sprint(entry.Data[logrus.ErrorKey])
		case "Scan result applied":
			summary = entry.Data["set_aside"].(int)
		}
	}
	require.Equal(t, 2, summary)
	require.Len(t, reasons, 2)
	require.Contains(t, reasons["conflict"], "already exists")
	require.Contains(t, reasons, "../escape")
}

func TestMediaScanApplyFailureReturnsToReadyWithItsResult(t *testing.T) {
	// An entry that passes the check but fails inside the Library transaction fails the apply and
	// leaves the Library and the result as they were. A trigger on the Library's SQLite file
	// aborts the update an unchanged copy takes.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	position := saveVerifyFile(t, exe, volume, media, "file", []byte("content"))
	require.NoError(t, os.WriteFile(filepath.Join(volume.Root, "added"), []byte("new"), 0644))
	id, run := createVerifyJob(t, exe, volume)
	run()
	waitVerifyIdle(t, exe, id, entity.JobStatus_JOB_STATUS_READY)

	libraryDB, err := resource.OpenSQLite(libraryPath(exe))
	require.NoError(t, err)
	require.NoError(t, libraryDB.Exec("CREATE TRIGGER block_position_update BEFORE UPDATE ON positions "+
		"BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error)
	failed := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, failed.Status)
	require.Contains(t, failed.Error, "blocked")
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, position.Path, positions[0].Path)

	// The kept result applies once the cause is gone.
	require.NoError(t, libraryDB.Exec("DROP TRIGGER block_position_update").Error)
	completed := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, completed.Status, completed.Error)
	positions, err = exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 2)
}

func libraryPath(exe *executor.Executor) string {
	path, _ := libraryPaths.Load(exe)
	return path.(string)
}

func TestMediaScanRecordsTheFilesystemSizeAsANewRecordsCapacity(t *testing.T) {
	// The disk reports 8 TiB for the whole disk; the record the Scan creates takes the size of the
	// mounted filesystem, as measured when the Scan read it.
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	_, err := exe.Lib().DeleteMedia(ctx, false, media.ID)
	require.NoError(t, err)
	writeScanFile(t, volume.Root, "a.txt", []byte("a"), 0o644, time.Unix(10, 0))

	reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateScanJobRequest{
		Spec: volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING),
	})
	require.NoError(t, err)
	waitScanStatus(t, exe, reply.Job.Id, entity.JobStatus_JOB_STATUS_READY)
	applied := applyScanJob(t, exe, reply.Job.Id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)

	total := filesystemTotal(t, volume.Root)
	stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, volume.Identity)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, total, stored.CapacityBytes)
	require.NotEqual(t, int64(8<<40), stored.CapacityBytes)
}

func TestMediaScanNamesANewRecordAfterTheSuggestedNameOrTheIdentity(t *testing.T) {
	// The record a Scan creates takes the name the Volume script suggested, else the identity; the Job
	// card shows the same name before the result is applied.
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		suggested string
		wantName  func(identity string) string
	}{
		{name: "a suggested name", suggested: "HSH721414ALN6M0 SN0A1B2C", wantName: func(string) string { return "HSH721414ALN6M0 SN0A1B2C" }},
		{name: "no suggested name", wantName: func(identity string) string { return identity }},
	} {
		t.Run(test.name, func(t *testing.T) {
			exe, volume, media := setupVerifyExecutor(t)
			_, err := exe.Lib().DeleteMedia(ctx, false, media.ID)
			require.NoError(t, err)
			facts := filepath.Join(filepath.Dir(filepath.Dir(volume.Root)), filepath.Base(filepath.Dir(volume.Root))+".json")
			data, err := os.ReadFile(facts)
			require.NoError(t, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(data, &fields))
			fields["name"] = test.suggested
			data, err = json.Marshal(fields)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(facts, data, 0o644))
			writeScanFile(t, volume.Root, "a.txt", []byte("a"), 0o644, time.Unix(10, 0))

			reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateScanJobRequest{
				Spec: volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING),
			})
			require.NoError(t, err)
			ready := waitScanStatus(t, exe, reply.Job.Id, entity.JobStatus_JOB_STATUS_READY)
			require.Equal(t, test.wantName(volume.Identity), ready.TargetName, "the Job shows the name before the apply")
			applied := applyScanJob(t, exe, reply.Job.Id, &entity.ApplyScanJobRequest{})
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)

			stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, volume.Identity)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, test.wantName(volume.Identity), stored.Name)
		})
	}
}

func TestMediaScanRecordsTheCapacityTheSessionReports(t *testing.T) {
	ctx := context.Background()
	exe, volume, media := setupVerifyExecutor(t)
	id, _ := createVerifyJob(t, exe, volume)
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = &entity.ScanMedia{Identity: "ABC001", Profile: entity.NewTapeProfile(nil, "")}
	reporting := func(capacity int64) *checkSession {
		reported := *media
		reported.CapacityBytes = capacity
		return &checkSession{root: volume.Root, media: &reported}
	}

	// A capacity the Session reports is recorded; none leaves the Media as it was.
	require.NoError(t, r.recordCapacity(ctx, &config, reporting(6<<40)))
	require.EqualValues(t, 6<<40, config.Media.CapacityBytes)
	var stored Config
	require.NoError(t, r.db.First(&stored, 1).Error)
	require.EqualValues(t, 6<<40, stored.Media.CapacityBytes)
	require.NoError(t, r.recordCapacity(ctx, &config, reporting(0)))
	require.EqualValues(t, 6<<40, config.Media.CapacityBytes)
	config.Media = &entity.ScanMedia{Identity: discIdentity, Profile: entity.NewDiscProfile("L")}
	require.NoError(t, r.recordCapacity(ctx, &config, reporting(0)))
	require.Zero(t, config.Media.CapacityBytes)
}

// filesystemTotal is the size of the filesystem at root, which a Volume's Media records as its capacity.
func filesystemTotal(t *testing.T, root string) int64 {
	t.Helper()
	stat := new(syscall.Statfs_t)
	require.NoError(t, syscall.Statfs(root, stat))
	return int64(stat.Blocks) * int64(stat.Bsize)
}
