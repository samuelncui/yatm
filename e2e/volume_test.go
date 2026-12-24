//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/executor"
	_ "github.com/samuelncui/yatm/internal/executor/archive"
	"github.com/samuelncui/yatm/internal/executor/executortest"
	_ "github.com/samuelncui/yatm/internal/executor/restore"
	_ "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

type volumeE2EFixture struct {
	db         *gorm.DB
	cli        *cliConnection
	paths      executor.Paths
	volumeRoot string
	device     string
	identity   string
	filesURL   string
	exe        *executor.Executor
	lib        *library.Library
	job        entity.JobServiceClient
	media      entity.MediaServiceClient
	archive    entity.ArchiveJobServiceClient
	restore    entity.RestoreJobServiceClient
	scan       entity.ScanJobServiceClient
	locations  entity.LocationServiceClient
	files      entity.FilesServiceClient
}

func TestVolumeArchiveRestoreScan(t *testing.T) {
	// Bound one complete mounted-Volume lifecycle and isolate all service state.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fixture := newVolumeE2EFixture(t, ctx)

	// The made-up Hard disk is listed with its filesystem identity before it has any Library record.
	devices := new(entity.ListDevicesResponse)
	cliResult(t, ctx, fixture.cli, devices, "device", "list")
	require.Len(t, devices.Devices, 1)
	require.Equal(t, fixture.device, devices.Devices[0].Device)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_VOLUME, devices.Devices[0].Kind)
	inspected := new(entity.InspectMediaResponse)
	cliResult(t, ctx, fixture.cli, inspected, "media", "inspect", "volume", "--device", fixture.device)
	require.Equal(t, fixture.identity, inspected.Identity)
	require.Nil(t, inspected.Media)

	// Archive two source files to the disk, which creates its Volume record, and verify their final physical paths and Library positions.
	contents := map[string][]byte{
		"dataset/changed.txt": []byte("before"),
		"dataset/removed.txt": []byte("removed"),
	}
	for name, content := range contents {
		filename := filepath.Join(fixture.paths.Source, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		require.NoError(t, os.WriteFile(filename, content, 0o644))
	}
	created, err := fixture.archive.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, fixture.cli, fixture.paths.Source, "dataset")},
	})
	require.NoError(t, err)
	archiveID := created.Job.Id
	waitForVolumeJobReady(t, ctx, fixture, archiveID)
	_, err = fixture.archive.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id: archiveID, Target: &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: fixture.device, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND,
			Name: "Offline Disk", Compression: offCompression(),
		},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, archiveID)

	// The publication created the Volume's Media, named by the target.
	recorded, err := fixture.lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, fixture.identity)
	require.NoError(t, err)
	require.NotNil(t, recorded)
	listedMedia, err := fixture.media.List(ctx, (&entity.MediaIds{Ids: []int64{recorded.ID}}).Pack())
	require.NoError(t, err)
	require.Len(t, listedMedia.Media, 1)
	media := listedMedia.Media[0]
	require.Equal(t, fixture.identity, media.Identity)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, media.Kind)
	require.Equal(t, "Offline Disk", media.Name)
	require.Equal(t, entity.MediaAccess_MEDIA_ACCESS_CONCURRENT_RANDOM, media.Capabilities.Read)
	require.Equal(t, entity.MediaAccess_MEDIA_ACCESS_CONCURRENT_RANDOM, media.Capabilities.Write)
	archived, err := fixture.archive.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: archiveID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, archived.Items, len(contents))
	items := make(map[string]*entity.ArchiveItem, len(archived.Items))
	for _, item := range archived.Items {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status)
		require.NotNil(t, item.MediaId)
		require.Equal(t, media.Id, *item.MediaId)
		actual, err := os.ReadFile(filepath.Join(fixture.volumeRoot, filepath.FromSlash(item.File.MediaPath)))
		require.NoError(t, err)
		require.Equal(t, contents[strings.TrimPrefix(item.File.TargetPath, "Unforged/Archive/")], actual)
		wantHash := sha256.Sum256(actual)
		for _, filename := range []string{
			filepath.Join(fixture.paths.Source, filepath.FromSlash(strings.TrimPrefix(item.File.TargetPath, "Unforged/Archive/"))),
			filepath.Join(fixture.volumeRoot, filepath.FromSlash(item.File.MediaPath)),
		} {
			entry, valid, err := signature.ReadCached(filename)
			require.NoError(t, err)
			require.True(t, valid)
			require.Equal(t, wantHash[:], entry.SHA256)
		}
		items[strings.TrimPrefix(item.File.TargetPath, "Unforged/Archive/")] = item
	}
	positionParent := path.Dir(items["dataset/changed.txt"].File.MediaPath) + "/"
	positions, err := fixture.media.ListPositions(ctx, &entity.ListMediaPositionsRequest{
		Id: media.Id, Directory: positionParent,
	})
	require.NoError(t, err)
	require.Len(t, positions.Positions, len(contents))

	// Position metadata remains queryable, but archived bytes are not served over HTTP.
	positionURL := fmt.Sprintf("%s/content/%d", fixture.filesURL, positions.Positions[0].Id)
	requireHTTPNotFound(t, ctx, http.MethodGet, positionURL)
	requireHTTPNotFound(t, ctx, http.MethodHead, positionURL)

	// Restore both archived Files through the same Volume and verify their bytes and SHA-256.
	fileIDs := make([]int64, 0, len(positions.Positions))
	for _, item := range archived.Items {
		fileIDs = append(fileIDs, item.File.Expected.FileId)
	}
	restoreCreated, err := fixture.restore.Create(ctx, &entity.CreateRestoreJobRequest{
		Spec: &entity.RestoreJobSpec{Destination: restoreDestination(t, ctx, fixture.cli, fixture.paths.Target), Selections: librarySelections(fileIDs...)},
	})
	require.NoError(t, err)
	restoreID := restoreCreated.Job.Id
	waitForVolumeJobReady(t, ctx, fixture, restoreID)
	_, err = fixture.restore.RestoreMedia(ctx, &entity.RestoreMediaRequest{
		Id: restoreID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: fixture.device},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, restoreID)
	for name, expected := range contents {
		actual, err := os.ReadFile(filepath.Join(fixture.paths.Target, "Unforged", "Archive", name))
		require.NoError(t, err)
		require.Equal(t, expected, actual)
		require.Equal(t, sha256.Sum256(expected), sha256.Sum256(actual))
		entry, valid, err := signature.ReadCached(filepath.Join(fixture.paths.Target, "Unforged", "Archive", name))
		require.NoError(t, err)
		require.True(t, valid)
		expectedSum := sha256.Sum256(expected)
		require.Equal(t, expectedSum[:], entry.SHA256)
	}

	// Create one added, changed, and removed physical fact, then run the default cached Scan through gRPC.
	changedPath := filepath.Join(fixture.volumeRoot, filepath.FromSlash(items["dataset/changed.txt"].File.MediaPath))
	removedPath := filepath.Join(fixture.volumeRoot, filepath.FromSlash(items["dataset/removed.txt"].File.MediaPath))
	changedContent := []byte("changed-content")
	require.NoError(t, os.WriteFile(changedPath, changedContent, 0o644))
	require.NoError(t, os.Remove(removedPath))
	addedPath := filepath.Join(fixture.volumeRoot, "manual", "added.txt")
	addedContent := []byte("added")
	addedModified := time.Unix(100, 0)
	require.NoError(t, os.MkdirAll(filepath.Dir(addedPath), 0o755))
	require.NoError(t, os.WriteFile(addedPath, addedContent, 0o640))
	require.NoError(t, os.Chtimes(addedPath, addedModified, addedModified))
	cachedID, cachedEntries := createVolumeScan(t, ctx, fixture, false)
	require.Len(t, cachedEntries, 3)
	changes := make(map[string]entity.ScanChange, len(cachedEntries))
	for _, entry := range cachedEntries {
		changes[entry.Path] = entry.Change
	}
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_ADDED, changes["manual/added.txt"])
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_CHANGED, changes[items["dataset/changed.txt"].File.MediaPath])
	require.Equal(t, entity.ScanChange_SCAN_CHANGE_REMOVED, changes[items["dataset/removed.txt"].File.MediaPath])
	cachedProgress, err := fixture.scan.GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: cachedID})
	require.NoError(t, err)
	require.Equal(t, int64(1), cachedProgress.AddedCount)
	require.Equal(t, int64(1), cachedProgress.ChangedCount)
	require.Equal(t, int64(1), cachedProgress.RemovedCount)
	// The completed Scan left the Volume's changed content and vanished copy pending, each with its record kept.
	pendingChanged := listVolumePositions(t, ctx, fixture, media.Id, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED)
	require.Len(t, pendingChanged, 1)
	require.Equal(t, items["dataset/changed.txt"].File.MediaPath, pendingChanged[0].Path)
	pendingVanished := listVolumePositions(t, ctx, fixture, media.Id, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED)
	require.Len(t, pendingVanished, 1)
	require.Equal(t, items["dataset/removed.txt"].File.MediaPath, pendingVanished[0].Path)
	resolved, err := fixture.media.ResolveDifferences(ctx, &entity.ResolveDifferencesRequest{
		Id: media.Id, Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT, Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE,
	})
	require.NoError(t, err)
	require.EqualValues(t, 2, resolved.PositionCount)
	require.Empty(t, listVolumePositions(t, ctx, fixture, media.Id,
		entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED))
	require.FileExists(t, addedPath)
	require.FileExists(t, changedPath)
	require.NoFileExists(t, removedPath)

	// Keep metadata stable while changing content, so Force rehash must detect the difference by SHA-256.
	addedInfo, err := os.Stat(addedPath)
	require.NoError(t, err)
	fullContent := []byte("other")
	require.Len(t, fullContent, len(addedContent))
	require.NoError(t, os.WriteFile(addedPath, fullContent, addedInfo.Mode()))
	require.NoError(t, os.Chmod(addedPath, addedInfo.Mode()))
	require.NoError(t, os.Chtimes(addedPath, addedInfo.ModTime(), addedInfo.ModTime()))
	forcedID, forcedEntries := createVolumeScan(t, ctx, fixture, true)
	// Unified Scan exposes the complete manifest, including unchanged observations.
	require.Len(t, forcedEntries, 2)
	var changedEntry *entity.ScanEntry
	for _, entry := range forcedEntries {
		if entry.Change == entity.ScanChange_SCAN_CHANGE_CHANGED {
			require.Nil(t, changedEntry, "only the modified file is a change")
			changedEntry = entry
		}
	}
	require.NotNil(t, changedEntry)
	require.Equal(t, "manual/added.txt", changedEntry.Path)
	forcedHash := sha256.Sum256(fullContent)
	changedHash, err := entity.SignatureSHA256(changedEntry.Signature)
	require.NoError(t, err)
	require.Equal(t, forcedHash[:], changedHash)
	require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISMATCH, changedEntry.Finding, "same size and mtime with other content is likely damage")
	// Other content behind equal size and mtime is damage: the Scan marked the copy damaged and kept its record.
	damagedCopies := listVolumePositions(t, ctx, fixture, media.Id, entity.PositionHealth_POSITION_HEALTH_DAMAGED)
	require.Len(t, damagedCopies, 1)
	require.Equal(t, "manual/added.txt", damagedCopies[0].Path)

	// Restoring the original bytes under the same mtime lets the next forced read find the copy unchanged and healthy again.
	require.NoError(t, os.WriteFile(addedPath, addedContent, addedInfo.Mode()))
	require.NoError(t, os.Chmod(addedPath, addedInfo.Mode()))
	require.NoError(t, os.Chtimes(addedPath, addedInfo.ModTime(), addedInfo.ModTime()))
	repairID, _ := createVolumeScan(t, ctx, fixture, true)
	require.Empty(t, listVolumePositions(t, ctx, fixture, media.Id, entity.PositionHealth_POSITION_HEALTH_DAMAGED))
	manualPositions, err := fixture.media.ListPositions(ctx, &entity.ListMediaPositionsRequest{
		Id: media.Id, Directory: "manual/",
	})
	require.NoError(t, err)
	require.Len(t, manualPositions.Positions, 1)
	addedHash := sha256.Sum256(addedContent)
	require.Equal(t, addedHash[:], manualPositions.Positions[0].Sha256)
	// Unknown inventory becomes an independently organized saved File only through explicit admission.
	// The archive copy and the later manual addition are both still unadmitted records on this Media.
	imported := new(entity.ImportPositionsResponse)
	cliResult(t, ctx, fixture.cli, imported, "files", "import-positions", decimal(manualPositions.Positions[0].Id))
	require.Equal(t, int64(1), imported.FileCount)
	// A repeated Media-scoped call merges into the File the explicit root created at the same path.
	repeated := new(entity.ImportPositionsResponse)
	cliResult(t, ctx, fixture.cli, repeated, "files", "import-positions", "--media-id", decimal(media.Id))
	require.Equal(t, int64(1), repeated.FileCount)
	require.Equal(t, int64(1), repeated.MergedCount)

	admitted, err := fixture.lib.GetByPath(ctx, library.Root.ID, path.Join("Unforged", media.Identity, "manual/added.txt"))
	require.NoError(t, err)
	require.NotNil(t, admitted)
	versions := new(entity.ListFileVersionsResponse)
	cliResult(t, ctx, fixture.cli, versions, "files", "versions", decimal(admitted.ID))
	require.NotEmpty(t, versions.Versions)
	cliResult(t, ctx, fixture.cli, new(entity.TrimLibraryResponse), "library", "trim", "--files")
	cliResult(t, ctx, fixture.cli, new(entity.FilesDetail), "files", "get", "--file-id", decimal(admitted.ID))

	// Delete only Media metadata after proving that every surviving physical file remains intact.
	_, err = fixture.media.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{media.Id}})
	require.NoError(t, err)
	listed, err := fixture.media.List(ctx, (&entity.MediaIds{Ids: []int64{media.Id}}).Pack())
	require.NoError(t, err)
	require.Empty(t, listed.Media)
	require.FileExists(t, changedPath)
	require.FileExists(t, addedPath)
	require.NoFileExists(t, removedPath)

	// A Media Scan of the Volume without a record creates the record when it applies its result:
	// every file is added.
	rebuildID, rebuildEntries := createVolumeScan(t, ctx, fixture, false)
	require.Len(t, rebuildEntries, 2)
	recreated, err := fixture.lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, media.Identity)
	require.NoError(t, err)
	require.NotNil(t, recreated)
	require.NotEqual(t, media.Id, recreated.ID)
	rebuilt, err := fixture.lib.ListMediaFilePositions(ctx, recreated.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, rebuilt, 2)

	_, err = fixture.job.Delete(ctx, &entity.DeleteJobsRequest{Ids: []int64{archiveID, restoreID, cachedID, forcedID, repairID, rebuildID}})
	require.NoError(t, err)
	jobs, err := fixture.job.List(ctx, &entity.ListJobsRequest{Filter: &entity.JobFilter{}})
	require.NoError(t, err)
	require.Len(t, jobs.Jobs, 1, "source scans have an independent Job lifecycle")
	require.Equal(t, entity.JobKind_JOB_KIND_SCAN, jobs.Jobs[0].Kind)
	_, err = fixture.job.Delete(ctx, &entity.DeleteJobsRequest{Ids: []int64{jobs.Jobs[0].Id}})
	require.NoError(t, err)
}

func newVolumeE2EFixture(t *testing.T, ctx context.Context) *volumeE2EFixture {
	t.Helper()

	// Create isolated storage and register one mounted-Volume discovery root.
	root := t.TempDir()
	executorDB, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB := resourcetest.OpenCatalog(t)
	appSettings := settingspkg.New(libraryDB, settingspkg.PreviewDefinition{})
	lib := library.NewWithSettings(libraryDB, appSettings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, appSettings.AutoMigrate())
	paths := executor.Paths{
		Work: filepath.Join(root, "work"), Source: filepath.Join(root, "source"),
		Target: filepath.Join(root, "target"),
		Access: []executor.AccessRange{{Root: filepath.Join(root, "source")}, {Root: filepath.Join(root, "target")}},
	}
	require.NoError(t, lib.PrepareTemporary(paths.Work))
	volumes := executortest.New(t)
	device, identity, volumeRoot := volumes.Add(t, "ata-offline-disk", false)
	var scripts executor.Scripts
	volumes.Configure(&scripts)
	exe := executor.New(executorDB, lib, appSettings, nil, paths, scripts, nil)
	volumes.Use(exe)
	require.NoError(t, exe.AutoMigrate())
	require.NoError(t, exe.ReconcileStorage(ctx))

	// Run every business operation through the shipped CLI against a loopback service.
	api := apis.New(lib, exe, appSettings)
	conn := serveCLI(t, api, exe)
	conn.volumes, conn.lib = volumes, lib
	// Expose only generated clients to the E2E flow.
	return &volumeE2EFixture{
		db: libraryDB, paths: paths, volumeRoot: volumeRoot, device: device, identity: identity, filesURL: conn.url + "/files", cli: conn, exe: exe, lib: lib,
		job: entity.NewJobServiceClient(conn), media: entity.NewMediaServiceClient(conn),
		archive: entity.NewArchiveJobServiceClient(conn), restore: entity.NewRestoreJobServiceClient(conn),
		scan:  entity.NewScanJobServiceClient(conn),
		files: entity.NewFilesServiceClient(conn), locations: entity.NewLocationServiceClient(conn),
	}
}

func TestVolumeKeepsLongPaths(t *testing.T) {
	// Two files have the longest paths that every directory of the workflow lets the operating system open,
	// in random three-byte characters, and differ in their last byte alone.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fixture := newVolumeE2EFixture(t, ctx)
	const restored, spare = "Unforged/Archive/", 128
	longest := 0
	for _, root := range []string{fixture.paths.Source, fixture.volumeRoot, fixture.paths.Target, fixture.paths.Work} {
		root, err := filepath.EvalSymlinks(filepath.Dir(root))
		require.NoError(t, err)
		longest = max(longest, len(root))
	}
	random := rand.New(rand.NewPCG(1, 2))
	var name strings.Builder
	for limit := unix.PathMax - longest - len(restored) - spare; name.Len() < limit-255; {
		for range 80 {
			name.WriteRune(rune(0x4e00 + random.IntN(0x5000)))
		}
		name.WriteByte('/')
	}
	names := []string{name.String() + "leaf1", name.String() + "leaf2"}
	contents := make(map[string][]byte, len(names))
	for index, name := range names {
		contents[name] = fmt.Appendf(nil, "content %d", index)
		filename := filepath.Join(fixture.paths.Source, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		require.NoError(t, os.WriteFile(filename, contents[name], 0o644))
	}

	// A Location Scan records the originals, and an Archive of the whole Location their copies.
	created, err := fixture.archive.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, fixture.cli, fixture.paths.Source, "")},
	})
	require.NoError(t, err)
	waitForVolumeJobReady(t, ctx, fixture, created.Job.Id)
	_, err = fixture.archive.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id: created.Job.Id, Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: fixture.device,
			Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Name: "Long paths", Compression: offCompression()},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, created.Job.Id)
	librarytest.RequirePathTrees(t, fixture.db)
	media, err := fixture.lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, fixture.identity)
	require.NoError(t, err)
	require.NotNil(t, media)
	copies, err := fixture.lib.ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, copies, len(names))

	// A Media Scan reads both copies at their paths and finds them unchanged.
	_, entries := createVolumeScan(t, ctx, fixture, true)
	scanned := make(map[string]entity.ScanChange)
	for _, entry := range entries {
		scanned[entry.Path] = entry.Change
	}
	require.Equal(t, map[string]entity.ScanChange{copies[0].Path: entity.ScanChange_SCAN_CHANGE_UNCHANGED,
		copies[1].Path: entity.ScanChange_SCAN_CHANGE_UNCHANGED}, scanned)

	// A Restore writes both files again, each with its own content.
	archived, err := fixture.archive.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: created.Job.Id, Limit: 10})
	require.NoError(t, err)
	var fileIDs []int64
	for _, item := range archived.Items {
		fileIDs = append(fileIDs, item.File.Expected.FileId)
	}
	restore, err := fixture.restore.Create(ctx, &entity.CreateRestoreJobRequest{
		Spec: &entity.RestoreJobSpec{Destination: restoreDestination(t, ctx, fixture.cli, fixture.paths.Target), Selections: librarySelections(fileIDs...)},
	})
	require.NoError(t, err)
	waitForVolumeJobReady(t, ctx, fixture, restore.Job.Id)
	_, err = fixture.restore.RestoreMedia(ctx, &entity.RestoreMediaRequest{
		Id: restore.Job.Id, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: fixture.device},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, restore.Job.Id)
	found := make(map[string]bool)
	require.NoError(t, filepath.WalkDir(fixture.paths.Target, func(filename string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(filename)
		found[string(content)] = true
		return err
	}))
	require.Equal(t, map[string]bool{"content 0": true, "content 1": true}, found)
	librarytest.RequirePathTrees(t, fixture.db)

	// A backup makes the same copies and originals in another Library.
	var backup bytes.Buffer
	types := []entity.LibraryEntityType{entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_MEDIA,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_POSITION, entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_LOCATION,
		entity.LibraryEntityType_LIBRARY_ENTITY_TYPE_FILE_LOCATION}
	require.NoError(t, fixture.lib.Export(ctx, &backup, types))
	otherDB := resourcetest.OpenCatalog(t)
	other := library.New(otherDB)
	require.NoError(t, other.AutoMigrate())
	require.NoError(t, other.Import(ctx, &backup, false))
	librarytest.RequirePathTrees(t, otherDB)
	paths := func(db *gorm.DB, table string) []string {
		var result []string
		require.NoError(t, db.Table(table).Order("path").Pluck("path", &result).Error)
		return result
	}
	for _, table := range []string{"positions", "file_locations"} {
		require.Equal(t, paths(fixture.db, table), paths(otherDB, table))
	}
}

// createVolumeScan reads the Volume on the fixture's disk, waits for the Scan to apply its result
// and complete, and returns the Scan's entries.
func createVolumeScan(
	t *testing.T,
	ctx context.Context,
	fixture *volumeE2EFixture,
	forceRehash bool,
) (int64, []*entity.ScanEntry) {
	t.Helper()

	policy := entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING
	if forceRehash {
		policy = entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	}
	created, err := fixture.scan.Create(ctx, &entity.CreateScanJobRequest{
		Spec: &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: fixture.device}, SignaturePolicy: policy},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, created.Job.Id)
	reply, err := fixture.scan.ListEntries(ctx, &entity.ListScanJobEntriesRequest{
		Id: created.Job.Id, Limit: 100,
	})
	require.NoError(t, err)
	require.False(t, reply.HasMore)
	return created.Job.Id, reply.Entries
}

// listVolumePositions returns the Media's file copies whose health is one of the given values.
func listVolumePositions(t *testing.T, ctx context.Context, fixture *volumeE2EFixture, mediaID int64, health ...entity.PositionHealth) []*entity.Position {
	t.Helper()
	reply, err := fixture.media.ListPositions(ctx, &entity.ListMediaPositionsRequest{Id: mediaID, Health: health})
	require.NoError(t, err)
	return reply.Positions
}

func waitForVolumeJobReady(t *testing.T, ctx context.Context, fixture *volumeE2EFixture, id int64) {
	// Poll within the caller's deadline without retaining a ticker afterward.
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		// Observe runner lifetime first so a stopped decision uses a newer durable checkpoint.
		running := fixture.exe.IsRunning(id)
		reply, err := fixture.job.Get(ctx, &entity.GetJobRequest{Id: id})
		require.NoError(t, err)
		job := reply.Job
		if job.Status == entity.JobStatus_JOB_STATUS_READY && job.Phase == entity.JobPhase_JOB_PHASE_UNSPECIFIED {
			return
		}
		if !running {
			failVolumeJob(t, ctx, fixture.job, job)
		}
		waitVolumeJobTick(t, ctx, ticker)
	}
}

func waitForVolumeJobCompleted(t *testing.T, ctx context.Context, fixture *volumeE2EFixture, id int64) {
	// Poll within the caller's deadline without retaining a ticker afterward.
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		// Observe runner lifetime first so a stopped decision uses a newer durable checkpoint.
		running := fixture.exe.IsRunning(id)
		reply, err := fixture.job.Get(ctx, &entity.GetJobRequest{Id: id})
		require.NoError(t, err)
		job := reply.Job
		if job.Status == entity.JobStatus_JOB_STATUS_COMPLETED {
			// A completed Job may still hold its exclusive device lease; wait for the runner to stop.
			if !running {
				return
			}
			waitVolumeJobTick(t, ctx, ticker)
			continue
		}
		if !running {
			failVolumeJob(t, ctx, fixture.job, job)
		}
		waitVolumeJobTick(t, ctx, ticker)
	}
}

func failVolumeJob(t *testing.T, ctx context.Context, client entity.JobServiceClient, job *entity.Job) {
	t.Helper()
	t.Fatalf("job %d stopped at %s/%s:\n%s", job.Id, job.Status, job.Phase, jobLogText(t, client, job.Id))
}

func waitVolumeJobTick(t *testing.T, ctx context.Context, ticker *time.Ticker) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-ticker.C:
	}
}

// offCompression is the concrete Compression choice of a write that compresses nothing.
func offCompression() *entity.CompressionOptions {
	return &entity.CompressionOptions{
		Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(1), FrameSizeMib: proto.Uint32(16),
	}
}

func TestVolumeFormatThroughTheCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fixture := newVolumeE2EFixture(t, ctx)
	blank := fixture.cli.volumes.AddBlank(t, "ata-blank-disk")

	// A disk without a filesystem reports no identity and nothing to erase.
	inspected := new(entity.InspectMediaResponse)
	cliResult(t, ctx, fixture.cli, inspected, "media", "inspect", "volume", "--device", blank)
	require.Empty(t, inspected.Identity)
	require.Empty(t, inspected.Signatures)

	// FORMAT the disk through an Archive; the CLI mapping repeats the device name as its confirmation.
	require.NoError(t, os.MkdirAll(filepath.Join(fixture.paths.Source, "dataset"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(fixture.paths.Source, "dataset", "a.txt"), []byte("formatted"), 0o644))
	created, err := fixture.archive.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, fixture.cli, fixture.paths.Source, "dataset")},
	})
	require.NoError(t, err)
	waitForVolumeJobReady(t, ctx, fixture, created.Job.Id)
	_, err = fixture.archive.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id: created.Job.Id, Target: &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: blank, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
			Name: "Formatted Disk", Compression: offCompression(),
		},
	})
	require.NoError(t, err)
	waitForVolumeJobCompleted(t, ctx, fixture, created.Job.Id)

	// The publication registered the new filesystem as a Volume with the given name.
	formatted := fixture.cli.volumes.Scripts.Identity(t, "ata-blank-disk")
	require.NotEmpty(t, formatted)
	recorded, err := fixture.lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, formatted)
	require.NoError(t, err)
	require.NotNil(t, recorded)
	require.Equal(t, "Formatted Disk", recorded.Name)
	require.Positive(t, recorded.CapacityBytes)
	cliResult(t, ctx, fixture.cli, inspected, "media", "inspect", "volume", "--device", blank)
	require.Equal(t, formatted, inspected.Identity)
	require.NotNil(t, inspected.Media)

	// The disk is registered now, so a second FORMAT is refused and the Archive returns to choosing Media.
	require.NoError(t, os.WriteFile(filepath.Join(fixture.paths.Source, "dataset", "b.txt"), []byte("again"), 0o644))
	again, err := fixture.archive.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, fixture.cli, fixture.paths.Source, "dataset/b.txt")},
	})
	require.NoError(t, err)
	waitForVolumeJobReady(t, ctx, fixture, again.Job.Id)
	_, err = fixture.archive.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id: again.Job.Id, Target: &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: blank, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: offCompression(),
		},
	})
	require.NoError(t, err)
	waitForVolumeJobReady(t, ctx, fixture, again.Job.Id)
	require.Equal(t, 1, fixture.cli.volumes.Scripts.FormatCalls(t), "a registered disk is not formatted again")
}
