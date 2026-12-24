package scan

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	previewpkg "github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func setupScanExecutor(t *testing.T) (*executor.Executor, *diskVolume, *library.Media) {
	t.Helper()
	return setupScanExecutorWithPreview(t, nil)
}

func setupScanExecutorWithPreview(t *testing.T, previews executor.Previewer) (*executor.Executor, *diskVolume, *library.Media) {
	t.Helper()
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
	volume := newDiskVolume(t, volumes, "fixture")
	profile := entity.NewVolumeProfile("", false)
	media, err := lib.CreateMedia(context.Background(), &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: volume.Identity, Name: "fixture",
		Profile: profile, CreatedAtNS: time.Now().UnixNano(),
	})
	require.NoError(t, err)

	var scripts executor.Scripts
	volumes.Configure(&scripts)
	exe := executor.New(executorDB, lib, settings, nil, executor.Paths{
		Work: filepath.Join(root, "work"),
	}, scripts, previews)
	volumes.Use(exe)
	require.NoError(t, exe.AutoMigrate())
	return exe, volume, media
}

func testSettings(t *testing.T, db *gorm.DB) *settingspkg.Module {
	t.Helper()
	module := settingspkg.New(db, settingspkg.PreviewDefinition{
		Default:  func() (*entity.PreviewSettings, error) { return previewpkg.SettingsFromConfig(previewpkg.Config{}) },
		Validate: previewpkg.ValidateSettings,
	})
	return module
}

func commitScanPositions(
	t *testing.T,
	exe *executor.Executor,
	media *library.Media,
	files ...*library.MediaFile,
) {
	t.Helper()
	_, err := exe.Lib().CommitMedia(context.Background(), media, func(
		_ context.Context,
		yield func(*library.MediaFile) error,
	) error {
		for _, file := range files {
			if err := yield(file); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
}

func writeScanFile(t *testing.T, root, name string, data []byte, mode fs.FileMode, modified time.Time) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
	require.NoError(t, os.WriteFile(filename, data, mode))
	require.NoError(t, os.Chmod(filename, mode))
	require.NoError(t, os.Chtimes(filename, modified, modified))
}

// createScanJob starts a Media Scan of the Volume that reuses valid signature cache entries, or
// reads every file when forceRehash is set.
func createScanJob(t *testing.T, exe *executor.Executor, volume *diskVolume, forceRehash bool) *executor.Job {
	t.Helper()
	policy := entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
	if forceRehash {
		policy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{Spec: volumeScanSpec(volume.Identity, policy)})
	require.NoError(t, err)
	return &executor.Job{ID: reply.Job.Id}
}

// scanToCompletion runs a Media Scan of the Volume, which applies its result, and returns the Job once
// it is COMPLETED.
func scanToCompletion(t *testing.T, exe *executor.Executor, volume *diskVolume, forceRehash bool) *executor.Job {
	t.Helper()
	job := createScanJob(t, exe, volume, forceRehash)
	waitScanStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_COMPLETED)
	return job
}

func waitScanStatus(t *testing.T, exe *executor.Executor, id int64, status entity.JobStatus) *executor.Job {
	t.Helper()
	value, err := exe.GetJobRunner(context.Background(), id)
	require.NoError(t, err)
	runner := value.(*runner)
	require.Eventually(t, func() bool {
		record := new(executor.JobRecord)
		err := runner.db.First(record, 1).Error
		return err == nil && record.Status == status && !exe.IsRunning(id)
	}, 15*time.Second, 10*time.Millisecond)
	job, err := exe.GetJob(context.Background(), id)
	require.NoError(t, err)
	return job
}

func listScanEntries(t *testing.T, exe *executor.Executor, id int64) []*entity.ScanEntry {
	t.Helper()
	reply, err := (&service{exe: exe}).ListEntries(context.Background(), &entity.ListScanJobEntriesRequest{
		Id: id, Limit: executor.MaxJobResultPageSize,
	})
	require.NoError(t, err)
	require.False(t, reply.HasMore)
	var changes []*entity.ScanEntry
	for _, entry := range reply.Entries {
		if entry.Change != entity.ScanChange_SCAN_CHANGE_UNCHANGED {
			changes = append(changes, entry)
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes
}

// scanMedia is the identified medium a Media Scan of the record holds.
func scanMedia(media *library.Media) *entity.ScanMedia {
	return &entity.ScanMedia{MediaId: media.ID, Identity: media.Identity, Profile: media.Profile}
}

// tapeScanConfig is the configuration of a Media Scan of a Tape, for tests that drive a fake session
// without a device: it reads every file and takes no signature policy.
func tapeScanConfig() *Config {
	return frozenLimits(&Config{Spec: &entity.ScanJobSpec{Target: tapeDevice()}})
}

func TestScanManifestPagesAndInventoryHoldEveryPath(t *testing.T) {
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	paths := []string{"a/x", "a.txt", "a-/x", "a0/x", "z"}
	for index := 0; index < batchSize+17; index++ {
		paths = append(paths, fmt.Sprintf("file-%04d", index))
	}
	for index := len(paths) - 1; index >= 0; index-- {
		writeScanFile(t, volume.Root, paths[index], nil, 0644, time.Unix(1, 0))
	}
	job := scanToCompletion(t, exe, volume, false)
	var after string
	var observed []string
	for {
		page, err := (&service{exe: exe}).ListEntries(ctx, &entity.ListScanJobEntriesRequest{Id: job.ID, Limit: 17, Cursor: after})
		require.NoError(t, err)
		for _, entry := range page.Entries {
			require.Greater(t, entry.Id, int64(0))
			after = strconv.FormatInt(entry.Id, 10)
			observed = append(observed, entry.Path)
		}
		if !page.HasMore {
			break
		}
	}
	sort.Strings(paths)
	sort.Strings(observed)
	require.Equal(t, paths, observed)

	// A medium without recorded copies adds every observed file when the Scan applies its result.
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 1000)
	require.NoError(t, err)
	var published []string
	for _, position := range positions {
		published = append(published, position.Path)
	}
	sort.Strings(published)
	require.Equal(t, paths, published)
}

func TestMediaScanLeavesVolumeDifferencesPendingUntilResolved(t *testing.T) {
	// Establish Library positions and physical added, changed, removed, and unchanged paths.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	oldChanged := sha256.Sum256([]byte("old-changed"))
	removed := sha256.Sum256([]byte("removed"))
	stable := sha256.Sum256([]byte("stable"))
	commitScanPositions(t, exe, media,
		&library.MediaFile{Path: "changed.txt", Size: 11, Mode: 0o644, ModTime: modified, Hash: oldChanged[:]},
		&library.MediaFile{Path: "removed.txt", Size: 7, Mode: 0o644, ModTime: modified, Hash: removed[:]},
		&library.MediaFile{Path: "stable.txt", Size: 6, Mode: 0o644, ModTime: modified, Hash: stable[:]},
	)
	writeScanFile(t, volume.Root, "added.txt", []byte("added"), 0o600, modified)
	writeScanFile(t, volume.Root, "changed.txt", []byte("new-changed"), 0o644, modified.Add(time.Second))
	writeScanFile(t, volume.Root, "stable.txt", []byte("stable"), 0o644, modified)
	require.NoError(t, os.Symlink("stable.txt", filepath.Join(volume.Root, "ignored-link")))
	require.NoError(t, os.Mkdir(filepath.Join(volume.Root, "empty"), 0o755))

	// The Scan reads every file, since no cache entry exists yet, caches what it read and applies its
	// result.
	job := createScanJob(t, exe, volume, false)
	completed := waitScanStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_COMPLETED)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, completed.Phase)
	entries := listScanEntries(t, exe, job.ID)
	require.Len(t, entries, 3)
	require.Equal(t, []string{"added.txt", "changed.txt", "removed.txt"}, []string{
		entries[0].Path, entries[1].Path, entries[2].Path,
	})
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_ADDED, entries[0].Change)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, entries[1].Change)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_REMOVED, entries[2].Change)
	require.Len(t, signatureHash(entries[0].Signature), sha256.Size)
	require.Len(t, signatureHash(entries[1].Signature), sha256.Size)
	for _, entry := range entries[:2] {
		cachedEntry, valid, err := signature.ReadCached(filepath.Join(volume.Root, entry.Path))
		require.NoError(t, err)
		require.True(t, valid)
		require.Equal(t, signatureHash(entry.Signature), cachedEntry.SHA256)
	}

	// The new file is added; the changed and the vanished copy keep their records as pending
	// differences, the changed one with what the read found.
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"added.txt", "changed.txt", "removed.txt", "stable.txt"}, []string{
		positions[0].Path, positions[1].Path, positions[2].Path, positions[3].Path,
	})
	newChanged := sha256.Sum256([]byte("new-changed"))
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, positions[1].HealthStatus)
	require.Equal(t, oldChanged[:], signatureHash(positions[1].Signature))
	require.Equal(t, newChanged[:], signatureHash(positions[1].HealthDetail.GetObserved().GetSignature()))
	require.Equal(t, job.ID, positions[1].HealthDetail.GetJobId())
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED, positions[2].HealthStatus)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, positions[3].HealthStatus)

	// Resolving takes the current content and removes the vanished record.
	resolved, err := exe.Lib().ResolveDifferences(ctx, media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT,
		entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
	require.NoError(t, err)
	require.EqualValues(t, 2, resolved)
	positions, err = exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"added.txt", "changed.txt", "stable.txt"}, []string{
		positions[0].Path, positions[1].Path, positions[2].Path,
	})
	require.Empty(t, positions[0].StorageOrder())
	require.Equal(t, newChanged[:], signatureHash(positions[1].Signature))
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, positions[1].HealthStatus)
	data, err := os.ReadFile(filepath.Join(volume.Root, "changed.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("new-changed"), data)
}

func TestMediaScanReportsAndAppliesStoredSizes(t *testing.T) {
	// Walked entries (added, changed and unchanged) report the stored size their inventory observed;
	// a vanished copy was not walked and has none. Applying stores the observed sizes.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	// The walked files are marked zstd copies, read through the algorithm their inventory names.
	compressed := func(name string, content []byte, mode os.FileMode, mtime time.Time) int64 {
		filename := filepath.Join(volume.Root, name)
		stored := writeCompressedCopy(t, filename, content, compression.Zstd)
		require.NoError(t, os.Chmod(filename, mode))
		require.NoError(t, os.Chtimes(filename, mtime, mtime))
		return stored
	}
	added := compressed("added.txt.yatm.zst", []byte("added"), 0o600, modified)
	changed := compressed("changed.txt.yatm.zst", []byte("new-changed"), 0o644, modified.Add(time.Second))
	stableStored := compressed("stable.txt.yatm.zst", []byte("stable"), 0o644, modified)
	oldChanged := sha256.Sum256([]byte("old-changed"))
	removed := sha256.Sum256([]byte("removed"))
	stable := sha256.Sum256([]byte("stable"))
	file := func(path string, size, stored int64, hash [32]byte) *library.MediaFile {
		return &library.MediaFile{Path: path, Size: size, StoredSize: proto.Int64(stored), Mode: 0o644, ModTime: modified, Hash: hash[:],
			StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}}
	}
	commitScanPositions(t, exe, media, file("changed.txt.yatm.zst", 11, changed+1, oldChanged),
		file("removed.txt.yatm.zst", 7, 3, removed), file("stable.txt.yatm.zst", 6, stableStored, stable))

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	session := &inventoryFixture{checkSession: checkSession{root: volume.Root, media: media},
		paths: []string{"added.txt.yatm.zst", "changed.txt.yatm.zst", "stable.txt.yatm.zst"}}
	require.NoError(t, r.readMediaScope(testAttemptContext(ctx), &config, &Scope{}, session))
	var rows []*Entry
	require.NoError(t, r.db.Order("path").Find(&rows).Error)
	reported := make(map[string]*int64, len(rows))
	changes := make(map[string]entity.ScanChange, len(rows))
	for _, row := range rows {
		reported[row.Path], changes[row.Path] = row.ToEntity().StoredSizeBytes, row.MatchedChange
	}
	require.Equal(t, map[string]entity.ScanChange{"added.txt.yatm.zst": entity.ScanChange_SCAN_CHANGE_ADDED,
		"changed.txt.yatm.zst": entity.ScanChange_SCAN_CHANGE_CHANGED, "removed.txt.yatm.zst": entity.ScanChange_SCAN_CHANGE_REMOVED,
		"stable.txt.yatm.zst": entity.ScanChange_SCAN_CHANGE_UNCHANGED}, changes)
	require.Equal(t, map[string]*int64{"added.txt.yatm.zst": proto.Int64(added), "changed.txt.yatm.zst": proto.Int64(changed),
		"removed.txt.yatm.zst": nil, "stable.txt.yatm.zst": proto.Int64(stableStored)}, reported)

	// The applied result keeps the changed copy's recorded stored size beside the observed one until
	// it is resolved; resolving stores the observed sizes and leaves the unchanged copy as it was.
	pending, _, err := exe.Lib().ListMediaPositionsByHealth(ctx, media.ID, []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED}, "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, proto.Int64(changed+1), pending[0].StoredSize)
	require.Equal(t, proto.Int64(changed), pending[0].HealthDetail.GetObserved().StoredSizeBytes)
	_, err = exe.Lib().ResolveDifferences(ctx, media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT,
		entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
	require.NoError(t, err)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	stored := make(map[string]*int64, len(positions))
	for _, position := range positions {
		stored[position.Path] = position.StoredSize
		require.Equal(t, "zstd", position.StorageMetadata.GetCompression(), position.Path)
	}
	require.Equal(t, map[string]*int64{"added.txt.yatm.zst": proto.Int64(added), "changed.txt.yatm.zst": proto.Int64(changed),
		"stable.txt.yatm.zst": proto.Int64(stableStored)}, stored)
}

func TestMediaEntryIsClassifiedOnceAfterTheRead(t *testing.T) {
	// A compressed copy whose size, mode and mtime equal its Position while a forced read finds other
	// content is classified once, by the comparison after the read, with the stored size its inventory
	// saw.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	before, stable, after := sha256.Sum256([]byte("before")), sha256.Sum256([]byte("stable")), sha256.Sum256([]byte("change"))
	copy := func(name string, content []byte) int64 {
		filename := filepath.Join(volume.Root, name)
		stored := writeCompressedCopy(t, filename, content, compression.Zstd)
		require.NoError(t, os.Chmod(filename, 0o644))
		require.NoError(t, os.Chtimes(filename, modified, modified))
		return stored
	}
	sameStored, stableStored := copy("same.txt.yatm.zst", []byte("change")), copy("stable.txt.yatm.zst", []byte("stable"))
	commitScanPositions(t, exe, media,
		&library.MediaFile{Path: "same.txt.yatm.zst", Size: 6, StoredSize: proto.Int64(sameStored + 1), Mode: 0o644, ModTime: modified, Hash: before[:],
			StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}},
		&library.MediaFile{Path: "stable.txt.yatm.zst", Size: 6, StoredSize: proto.Int64(stableStored), Mode: 0o644, ModTime: modified, Hash: stable[:],
			StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}})
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 2)
	stableSignature := positions[1].Signature

	id, _ := createPausedScanJob(t, exe, volume, volumeScanSpec(volume.Identity, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ))
	value, err := exe.GetJobRunner(ctx, id)
	require.NoError(t, err)
	r := value.(*runner)
	var config Config
	require.NoError(t, r.db.First(&config, 1).Error)
	config.Media = scanMedia(media)
	session := &inventoryFixture{checkSession: checkSession{root: volume.Root, media: media},
		paths: []string{"same.txt.yatm.zst", "stable.txt.yatm.zst"}}
	entries := func() map[string]*Entry {
		var rows []*Entry
		require.NoError(t, r.db.Order("path").Find(&rows).Error)
		result := make(map[string]*Entry, len(rows))
		for _, row := range rows {
			result[row.Path] = row
		}
		return result
	}

	// Enumeration and the read only record what they observe: no entry is related to its record yet.
	mustWalkInventory(t, r, session, chooseMediaRead(&config, session))
	require.NoError(t, r.readContent(testAttemptContext(ctx), &config, &Scope{}, r.mediaSource(&config, session), nil))
	observed := entries()
	for _, row := range observed {
		require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNSPECIFIED, row.MatchedChange, row.Path)
		require.False(t, row.ObservedUnread, row.Path)
	}

	// Until the comparison, progress reports what was found but counts no file as added or changed.
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Zero(t, progress.AddedCount+progress.ChangedCount+progress.UnchangedCount)
	require.Equal(t, after[:], signatureHash(observed["same.txt.yatm.zst"].ObservedSignature))
	require.Equal(t, proto.Int64(sameStored), observed["same.txt.yatm.zst"].ObservedStoredSize)
	requireResultsMatch(t, r)

	// The comparison decides each entry once from the complete observation and leaves its stored size.
	require.NoError(t, r.compareMedia(ctx, &config, &Scope{}))
	compared := entries()
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, compared["same.txt.yatm.zst"].MatchedChange)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, compared["same.txt.yatm.zst"].MatchedFinding, "other content behind an unchanged size and mtime")
	require.Equal(t, proto.Int64(sameStored), compared["same.txt.yatm.zst"].ObservedStoredSize)
	changedSignature, err := entity.NewFileSignature(after[:], 6)
	require.NoError(t, err)
	require.Equal(t, changedSignature, compared["same.txt.yatm.zst"].ObservedSignature)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, compared["stable.txt.yatm.zst"].MatchedChange)
	require.Equal(t, stableSignature, compared["stable.txt.yatm.zst"].ObservedSignature, "equal content keeps its signature")
	requireResultsMatch(t, r)

	// Applying marks the likely damage damaged, keeping its record, and leaves the unchanged Position.
	require.NoError(t, r.applyResult(ctx, &config, false))
	positions, err = exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 2)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, positions[0].HealthStatus)
	require.Equal(t, before[:], signatureHash(positions[0].Signature))
	require.Equal(t, proto.Int64(sameStored+1), positions[0].StoredSize)
	require.Equal(t, stable[:], signatureHash(positions[1].Signature))
	require.Equal(t, proto.Int64(stableStored), positions[1].StoredSize)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, positions[1].HealthStatus)
}

func TestMediaScanForcedReadFindsContentBehindStableMetadata(t *testing.T) {
	// Preserve metadata while changing content relative to the Library Position, behind a valid cache
	// entry of the earlier content.
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(20, 0)
	oldHash := sha256.Sum256([]byte("before"))
	commitScanPositions(t, exe, media, &library.MediaFile{
		Path: "same.txt", Size: 6, Mode: 0o644, ModTime: modified, Hash: oldHash[:],
	})
	stableHash := sha256.Sum256([]byte("stable"))
	commitScanPositions(t, exe, media, &library.MediaFile{
		Path: "stable.txt", Size: 6, Mode: 0o644, ModTime: modified, Hash: stableHash[:],
	})
	writeScanFile(t, volume.Root, "same.txt", []byte("before"), 0o644, modified)
	writeScanFile(t, volume.Root, "stable.txt", []byte("stable"), 0o644, modified)
	primeSignatureCache(t, filepath.Join(volume.Root, "same.txt"))
	if _, valid, err := signature.ReadCached(filepath.Join(volume.Root, "same.txt")); err != nil || !valid {
		t.Skip("temporary filesystem does not support signature xattrs")
	}
	writeScanFile(t, volume.Root, "same.txt", []byte("change"), 0o644, modified)

	// A Scan that reuses valid cache entries trusts the stale one and skips the metadata-stable path.
	cached := scanToCompletion(t, exe, volume, false)
	require.Empty(t, listScanEntries(t, exe, cached.ID))

	// A forced read reads the content, reports likely damage, marks it damaged and refreshes the cache.
	forced := scanToCompletion(t, exe, volume, true)
	entries := listScanEntries(t, exe, forced.ID)
	require.Len(t, entries, 1)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, entries[0].Change)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, entries[0].Finding)
	newHash := sha256.Sum256([]byte("change"))
	require.Equal(t, newHash[:], signatureHash(entries[0].Signature))
	entry, valid, err := signature.ReadCached(filepath.Join(volume.Root, "same.txt"))
	require.NoError(t, err)
	require.True(t, valid)
	require.Equal(t, newHash[:], entry.SHA256)
	positions, err := exe.Lib().ListMediaFilePositions(context.Background(), media.ID, "", 10)
	require.NoError(t, err)
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, positions[0].HealthStatus)
	require.Equal(t, oldHash[:], signatureHash(positions[0].Signature))

	// Repeating a forced read finds the same damage against the kept record.
	repeated := scanToCompletion(t, exe, volume, true)
	entries = listScanEntries(t, exe, repeated.ID)
	require.Len(t, entries, 1)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, entries[0].Finding)
}

func TestScanUnavailableIsNotEmptyInventory(t *testing.T) {
	// An unavailable marker cannot authorize removing a known archived position.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	hash := sha256.Sum256([]byte("old"))
	commitScanPositions(t, exe, media, &library.MediaFile{Path: "old.txt", Size: 3, Mode: 0644, ModTime: time.Unix(1, 0), Hash: hash[:]})
	replug := hideDisk(t, volume)
	job := createScanJob(t, exe, volume, false)
	failed := waitScanStatus(t, exe, job.ID, entity.JobStatus_JOB_STATUS_FAILED)
	// A Scan that never identified its medium retains no result and cannot run again.
	require.Equal(t, entity.JobStatus_JOB_STATUS_PREPARING, failed.Checkpoint)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, failed.Phase)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)

	// A failed Media step publishes nothing: an unavailable marker never removes a known position.
	replug()
	failedJob, err := exe.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_FAILED, failedJob.Status)
	positions, err = exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
}

type inventoryFixture struct {
	checkSession
	paths   []string
	storage *entity.StoragePosition
}

// WalkInventory reports a marked compressed copy as a Volume inventory does and any other file as is.
func (s *inventoryFixture) WalkInventory(ctx context.Context, content func(read int), yield func(*mediapkg.InventoryEntry) error) error {
	for _, name := range s.paths {
		filename := filepath.Join(s.root, name)
		info, err := os.Stat(filename)
		if err != nil {
			return err
		}
		entry := &mediapkg.InventoryEntry{Path: name, Info: info, Storage: s.storage}
		mediapkg.InspectCopy(filename, entry)
		if err := yield(entry); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func TestMediaScanUnchangedCopyTakesTheObservedPlacement(t *testing.T) {
	// A copy whose content, mode and mtime equal its record is unchanged even where its recorded
	// placement is stale; applying keeps the record and takes the placement the Scan observed.
	ctx := context.Background()
	exe, volume, media := setupScanExecutor(t)
	modified := time.Unix(10, 0)
	filename := filepath.Join(volume.Root, "stable.txt.yatm.zst")
	stored := writeCompressedCopy(t, filename, []byte("stable"), compression.Zstd)
	require.NoError(t, os.Chmod(filename, 0o644))
	require.NoError(t, os.Chtimes(filename, modified, modified))
	hash := sha256.Sum256([]byte("stable"))
	commitScanPositions(t, exe, media, &library.MediaFile{Path: "stable.txt.yatm.zst", Size: 6, StoredSize: proto.Int64(stored + 1), Mode: 0o644,
		ModTime: modified, Hash: hash[:], StorageMetadata: &entity.StorageMetadata{Compression: "zstd"}})

	job := scanToCompletion(t, exe, volume, true)
	var row Entry
	value, err := exe.GetJobRunner(ctx, job.ID)
	require.NoError(t, err)
	require.NoError(t, value.(*runner).db.First(&row).Error)
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, row.MatchedChange)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, row.MatchedFinding)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, proto.Int64(stored), positions[0].StoredSize)
	require.Equal(t, hash[:], signatureHash(positions[0].Signature))
}

func TestScanTypeChangesRemoveOnlyOldRegularInventory(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			// A known archived regular path now denotes a non-managed filesystem object.
			ctx := context.Background()
			exe, volume, media := setupScanExecutor(t)
			hash := sha256.Sum256([]byte("old"))
			commitScanPositions(t, exe, media, &library.MediaFile{Path: "old.txt", Size: 3, Mode: 0644, ModTime: time.Unix(1, 0), Hash: hash[:]})
			filename := filepath.Join(volume.Root, "old.txt")
			if kind == "directory" {
				require.NoError(t, os.Mkdir(filename, 0755))
			} else {
				outside := filepath.Join(t.TempDir(), "outside.txt")
				require.NoError(t, os.WriteFile(outside, []byte("not archive content"), 0644))
				require.NoError(t, os.Symlink(outside, filename))
			}

			// Removing the vanished record deletes only the old catalog Position, not the replacement.
			job := scanToCompletion(t, exe, volume, false)
			entries := listScanEntries(t, exe, job.ID)
			require.Len(t, entries, 1)
			require.Equal(t, entity.ScanChange_SCAN_CHANGE_REMOVED, entries[0].Change)
			resolved, err := exe.Lib().ResolveDifferences(ctx, media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED,
				entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
			require.NoError(t, err)
			require.EqualValues(t, 1, resolved)
			positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
			require.NoError(t, err)
			require.Empty(t, positions)
			_, err = os.Lstat(filename)
			require.NoError(t, err)
		})
	}
}
