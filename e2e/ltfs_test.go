//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	_ "github.com/samuelncui/yatm/internal/executor/archive"
	_ "github.com/samuelncui/yatm/internal/executor/restore"
	_ "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	previewcore "github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
)

type legacyLibraryBackup struct {
	Files     []legacyFile     `json:"files"`
	Tapes     []*legacyTape    `json:"tapes"`
	Positions []legacyPosition `json:"positions"`
}

type legacyTape struct {
	ID            int64     `json:"id,omitempty"`
	Barcode       string    `json:"barcode,omitempty"`
	Name          string    `json:"name,omitempty"`
	SerialNumber  string    `json:"serial_number,omitempty"`
	Encryption    string    `json:"encryption,omitempty"`
	Format        string    `json:"format,omitempty"`
	CreateTime    time.Time `json:"create_time,omitempty"`
	CapacityBytes int64     `json:"capacity_bytes,omitempty"`
	WritenBytes   int64     `json:"writen_bytes,omitempty"`
}

type legacyFile struct {
	ID        int64     `json:"id"`
	ParentID  int64     `json:"parent_id"`
	Name      string    `json:"name"`
	Mode      uint32    `json:"mode"`
	ModTime   time.Time `json:"mod_time"`
	Hash      []byte    `json:"hash"`
	Signature []byte    `json:"signature"`
	Size      int64     `json:"size"`
}

type legacyPosition struct {
	ID        int64     `json:"id,omitempty"`
	FileID    int64     `json:"file_id,omitempty"`
	TapeID    int64     `json:"tape_id,omitempty"`
	Path      string    `json:"path,omitempty"`
	Mode      uint32    `json:"mode,omitempty"`
	ModTime   time.Time `json:"mod_time,omitempty"`
	WriteTime time.Time `json:"write_time,omitempty"`
	Size      int64     `json:"size,omitempty"`
	Hash      []byte    `json:"hash,omitempty"`
}

func testLTFSFileMount(t *testing.T) string {
	t.Helper()

	// Freeze the host's test selection in the adapter; Executor supplies only operation inputs.
	style := os.Getenv("YATM_E2E_LTFS_CAPTURE_INDEX")
	if style == "" {
		style = "directory"
	}
	require.Contains(t, []string{"directory", "bare"}, style)
	entrypoint := strings.ReplaceAll(testScript(t, "mount-file.sh"), "'", "'\"'\"'")
	script := filepath.Join(t.TempDir(), "mount")
	require.NoError(t, os.WriteFile(script, []byte(fmt.Sprintf(
		"#!/usr/bin/env bash\nexport YATM_E2E_LTFS_CAPTURE_INDEX=%s\nexec '%s'\n", style, entrypoint,
	)), 0o755))
	return script
}

func TestLTFSArchiveRestore(t *testing.T) {
	// Require the explicitly enabled official LTFS file-backend environment.
	if os.Getenv("YATM_E2E_LTFS") != "1" {
		t.Skip("set YATM_E2E_LTFS=1 to run the LTFS file-backend E2E test")
	}
	for _, command := range []string{"mkltfs", "ltfs", "fusermount"} {
		_, err := exec.LookPath(command)
		require.NoErrorf(t, err, "%s is required", command)
	}
	helper := requirePreviewHelper(t)

	// Bind isolated Library storage to the current typed Settings defaults.
	root := t.TempDir()
	executorDB, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	previewDefinition := settingspkg.PreviewDefinition{
		Default:  func() (*entity.PreviewSettings, error) { return previewcore.SettingsFromConfig(previewcore.Config{}) },
		Validate: previewcore.ValidateSettings,
	}
	appSettings := settingspkg.New(libraryDB, previewDefinition)
	lib := library.NewWithSettings(libraryDB, appSettings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, appSettings.AutoMigrate())

	// Keep Executor paths and virtual cartridges inside the test's temporary directory.
	scripts := executor.Scripts{Tapes: devicepkg.TapeScripts{
		Encrypt:  testScript(t, "encrypt-noop.sh"),
		Mkfs:     testScript(t, "mkfs-file.sh"),
		Mount:    testLTFSFileMount(t),
		Umount:   testScript(t, "umount-file-failures.sh"),
		ReadInfo: testScript(t, "read-info-file.sh"),
	}}
	paths := executor.Paths{
		Work: filepath.Join(root, "work"), Source: filepath.Join(root, "source"), Target: filepath.Join(root, "target"),
		Access: []executor.AccessRange{{Root: filepath.Join(root, "source")}, {Root: filepath.Join(root, "target")}},
	}
	require.NoError(t, lib.PrepareTemporary(paths.Work))
	failedDevice := filepath.Join(root, "failed-tapes", "ABC001")
	device := filepath.Join(root, "tapes", "ABC001")

	// Enable the real native helper through the same persisted Settings used by Archive and Scan.
	settings, err := appSettings.Preview.Current(context.Background())
	require.NoError(t, err)
	settings.Enabled, settings.Command = true, helper
	_, err = appSettings.Preview.Save(context.Background(), settings)
	require.NoError(t, err)
	previews, err := previewcore.NewWithSettings(context.Background(), "", paths.Work, appSettings.Preview.Current)
	require.NoError(t, err)
	exe := executor.New(executorDB, lib, appSettings, []string{failedDevice, device}, paths, scripts, previews)
	require.NoError(t, exe.AutoMigrate())
	require.NoError(t, exe.ReconcileStorage(context.Background()))

	// A real PNG below 512 KiB and larger binary files exercise both LTFS partitions.
	require.NoError(t, os.MkdirAll(filepath.Join(paths.Source, "dataset"), 0o755))
	image, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
	)
	require.NoError(t, err)
	fixtures := map[string][]byte{
		"a.bin":     bytes.Repeat([]byte("a"), 700*1024),
		"image.png": image,
		"m.bin":     bytes.Repeat([]byte("middle"), 140*1024),
		"z.bin":     bytes.Repeat([]byte("z"), 900*1024),
	}
	for name, content := range fixtures {
		require.NoError(t, os.WriteFile(filepath.Join(paths.Source, "dataset", name), content, 0o644))
	}

	// Serve the real generated gRPC and HTTP transfer APIs over loopback.
	api := apis.New(lib, exe, appSettings)
	conn := serveCLI(t, api, exe)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	jobClient := entity.NewJobServiceClient(conn)
	mediaClient := entity.NewMediaServiceClient(conn)
	filesClient := entity.NewFilesServiceClient(conn)
	previewClient := entity.NewPreviewServiceClient(conn)
	archiveClient := entity.NewArchiveJobServiceClient(conn)
	restoreClient := entity.NewRestoreJobServiceClient(conn)

	// Create and index the Archive; its independent Preview Job waits for the archived content.
	created, err := archiveClient.Create(ctx, &entity.CreateArchiveJobRequest{
		PreviewPolicy: entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY,
		Spec:          &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, conn, paths.Source, "dataset")},
	})
	require.NoError(t, err)
	archiveID := created.Job.Id
	waitForReadyJob(t, ctx, jobClient, archiveID)
	prepared, err := archiveClient.GetProgress(ctx, &entity.GetArchiveJobProgressRequest{Id: archiveID})
	require.NoError(t, err)
	require.Empty(t, prepared.PreviewError)
	require.Zero(t, prepared.PreviewJobId)

	// Fail once after a real LTFS unmount and verify that no checkpoint was published.
	_, err = archiveClient.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id:     archiveID,
		Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: failedDevice, Identity: "ABC001", Name: "E2E virtual tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(archiveID) }, time.Minute, 100*time.Millisecond)
	failed, err := jobClient.Get(ctx, &entity.GetJobRequest{Id: archiveID})
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, failed.Job.Status)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, failed.Job.Phase)
	require.NotEmpty(t, failed.Job.Error)
	failedItems, err := archiveClient.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: archiveID})
	require.NoError(t, err)
	require.Len(t, failedItems.Items, len(fixtures))
	for _, item := range failedItems.Items {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
		require.Nil(t, item.MediaId)
		require.Empty(t, item.File.MediaPath)
	}
	failedMedia, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.Nil(t, failedMedia)
	requireDeviceReleased(t, exe, device)
	requireDeviceRetained(t, exe, failedDevice)

	// Make the next normal unmount expose an invalid final Index and reject that checkpoint too.
	_, err = archiveClient.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id:     archiveID,
		Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: device, Identity: "ABC001", Name: "E2E virtual tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(archiveID) }, time.Minute, 100*time.Millisecond)
	invalidIndexJob, err := jobClient.Get(ctx, &entity.GetJobRequest{Id: archiveID})
	require.NoError(t, err)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, invalidIndexJob.Job.Status)
	require.Equal(t, entity.JobPhase_JOB_PHASE_UNSPECIFIED, invalidIndexJob.Job.Phase)
	require.NotEmpty(t, invalidIndexJob.Job.Error)
	invalidIndexItems, err := archiveClient.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: archiveID})
	require.NoError(t, err)
	require.Len(t, invalidIndexItems.Items, len(fixtures))
	for _, item := range invalidIndexItems.Items {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
		require.Nil(t, item.MediaId)
		require.Empty(t, item.File.MediaPath)
	}
	invalidMedia, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.Nil(t, invalidMedia)
	requireDeviceReleased(t, exe, device)
	invalidIndex, err := os.ReadFile(filepath.Join(
		paths.Work, "jobs", fmt.Sprint(archiveID), "tapes", "ABC001", "ABC001.schema",
	))
	require.NoError(t, err)
	require.Equal(t, "invalid final index\n", string(invalidIndex))

	// A third attempt clears the stale Index and commits through the same fresh virtual device.
	_, err = archiveClient.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id:     archiveID,
		Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: device, Identity: "ABC001", Name: "E2E virtual tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")},
	})
	require.NoError(t, err)
	waitForCompletedJob(t, ctx, jobClient, archiveID)
	reply, err := archiveClient.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: archiveID})
	require.NoError(t, err)
	archiveItems := reply.Items
	require.Len(t, archiveItems, len(fixtures))
	for _, item := range archiveItems {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status)
		require.NotNil(t, item.MediaId)
	}
	// The Preview Job is created once the Archive has completed.
	var previewID int64
	require.Eventually(t, func() bool {
		completed, err := archiveClient.GetProgress(ctx, &entity.GetArchiveJobProgressRequest{Id: archiveID})
		require.NoError(t, err)
		require.Empty(t, completed.PreviewError)
		previewID = completed.PreviewJobId
		return previewID != 0
	}, time.Minute, 100*time.Millisecond)
	waitForCompletedJob(t, ctx, jobClient, previewID)
	originalTape, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.NotNil(t, originalTape)
	require.NotNil(t, originalTape.Profile.GetTape().GetLtfs())

	// Verify size-only placement survives temporary names and puts only the PNG in the index partition.
	positions, err := lib.ListMediaFilePositions(ctx, originalTape.ID, "", len(fixtures))
	require.NoError(t, err)
	positionsByTarget := make(map[string]*library.Position, len(positions))
	targetByMediaPath := make(map[string]string, len(archiveItems))
	for _, item := range archiveItems {
		targetByMediaPath[item.File.MediaPath] = item.File.TargetPath
	}
	wantPartitions := map[string]string{
		"dataset/a.bin":     "b",
		"dataset/image.png": "a",
		"dataset/m.bin":     "b",
		"dataset/z.bin":     "b",
	}
	require.Len(t, positions, len(wantPartitions))
	for _, position := range positions {
		want, ok := wantPartitions[strings.TrimPrefix(targetByMediaPath[position.Path], "Unforged/Archive/")]
		require.True(t, ok, position.Path)
		require.Len(t, position.StorageOrder(), 17, position.Path)
		require.Equal(t, want[0], position.StorageOrder()[0], position.Path)
		require.NotNil(t, position.StorageMetadata, position.Path)
		metadata := position.StorageMetadata.GetLtfs()
		require.NotNil(t, metadata, position.Path)
		extents := metadata.Extents
		require.NotEmpty(t, extents, position.Path)
		firstExtent := extents[0]
		for _, extent := range extents {
			require.Equal(t, want, extent.Partition, position.Path)
			if extent.FileOffsetBytes < firstExtent.FileOffsetBytes {
				firstExtent = extent
			}
		}
		require.Equal(t, firstExtent.StartBlock, binary.BigEndian.Uint64(position.StorageOrder()[1:9]), position.Path)
		require.Equal(t, firstExtent.ByteOffset, binary.BigEndian.Uint64(position.StorageOrder()[9:17]), position.Path)
		targetPath, ok := targetByMediaPath[position.Path]
		require.True(t, ok, position.Path)
		positionsByTarget[targetPath] = position
	}
	requireTapeWriteOrder(t, archiveItems, positionsByTarget)

	// Keep the captured Index available for remount and durable metadata checks.
	archiveTapeDir := filepath.Join(paths.Work, "jobs", fmt.Sprint(archiveID), "tapes", "ABC001")
	schema, err := os.ReadFile(filepath.Join(archiveTapeDir, "ABC001.schema"))
	require.NoError(t, err)
	require.Contains(t, string(schema), "acp.signature")

	// Remount the cartridge and verify that LTFS persisted each canonical signature xattr.
	remountPoint, err := os.MkdirTemp(root, "ltfs-remount-")
	require.NoError(t, err)
	mountCmd := exec.CommandContext(ctx, scripts.Tapes.Mount)
	mountCmd.Env = append(os.Environ(),
		"DEVICE="+device, "MOUNT_POINT="+remountPoint, "TAPE_DIR="+archiveTapeDir,
	)
	mountOutput, err := mountCmd.CombinedOutput()
	require.NoErrorf(t, err, "remount LTFS cartridge:\n%s", mountOutput)
	for _, item := range archiveItems {
		expected := fixtures[filepath.Base(item.File.TargetPath)]
		cached, hit, readErr := signature.ReadCached(filepath.Join(remountPoint, filepath.FromSlash(item.File.MediaPath)))
		require.NoError(t, readErr)
		require.True(t, hit, item.File.MediaPath)
		require.Equal(t, int64(len(expected)), cached.Size)
		wantSum := sha256.Sum256(expected)
		require.Equal(t, wantSum[:], cached.SHA256)
	}
	unmountCmd := exec.CommandContext(ctx, testScript(t, "umount-file.sh"))
	unmountCmd.Env = append(os.Environ(), "DEVICE="+device, "MOUNT_POINT="+remountPoint, "TAPE_DIR="+archiveTapeDir)
	unmountOutput, err := unmountCmd.CombinedOutput()
	require.NoErrorf(t, err, "unmount remounted LTFS cartridge:\n%s", unmountOutput)
	require.NoError(t, os.Remove(remountPoint))

	// Inspect the registered Tape without changing its recorded archive content.
	inspected, err := mediaClient.Inspect(ctx, &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device})
	require.NoError(t, err)
	require.Equal(t, "ABC001", inspected.Identity)
	require.NotNil(t, inspected.Media)
	require.Equal(t, originalTape.ID, inspected.Media.Id)
	require.Equal(t, int64(len(fixtures)), inspected.FileCount)

	// Create a second Archive Job and append it to the same physical cartridge.
	appendedContent := []byte("cross-job append fixture")
	require.NoError(t, os.MkdirAll(filepath.Join(paths.Source, "additional"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(paths.Source, "additional", "appended.bin"), appendedContent, 0o644))
	appended, err := archiveClient.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, conn, paths.Source, "additional/appended.bin")},
	})
	require.NoError(t, err)
	appendArchiveID := appended.Job.Id
	waitForReadyJob(t, ctx, jobClient, appendArchiveID)
	_, err = archiveClient.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id:     appendArchiveID,
		Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: device, Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND},
	})
	require.NoError(t, err)
	waitForCompletedJob(t, ctx, jobClient, appendArchiveID)
	appendedItems, err := archiveClient.ListFiles(ctx, &entity.ListArchiveJobFilesRequest{Id: appendArchiveID})
	require.NoError(t, err)
	require.Len(t, appendedItems.Items, 1)
	appendedItem := appendedItems.Items[0]
	require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, appendedItem.Status)
	require.Equal(t, "Unforged/Archive/additional/appended.bin", appendedItem.File.TargetPath)
	require.Equal(t, appendedItem.File.TargetPath, appendedItem.File.MediaPath, "a new name is written without a path prefix")
	require.Equal(t, originalTape.ID, *appendedItem.MediaId)
	appendedMedia, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.Equal(t, originalTape.ID, appendedMedia.ID)
	appendedFile, err := lib.GetByPath(ctx, library.Root.ID, appendedItem.File.TargetPath)
	require.NoError(t, err)
	require.NotNil(t, appendedFile)
	// The first Job ran three Media operations: the failed unmount, the invalid final Index and the
	// commit. The failures name no Media; the append Job ran once.
	records := readMediaRecords(t, paths.Work, archiveID)
	require.Len(t, records, 3)
	for _, record := range records[:2] {
		require.Equal(t, "archive", record.Operation)
		require.Equal(t, "tape", record.Kind)
		require.Equal(t, "ABC001", record.Identity)
		require.Zero(t, record.MediaID)
		require.NotEmpty(t, record.Error)
	}
	require.Equal(t, "archive", records[2].Operation)
	require.Equal(t, "ABC001", records[2].Identity)
	require.Equal(t, originalTape.ID, records[2].MediaID)
	require.Empty(t, records[2].Error)
	requireUnknownTapeWrites(t, ctx, mediaClient, paths.Work, originalTape.ID, appendArchiveID, archiveID)
	appendRecords := readMediaRecords(t, paths.Work, appendArchiveID)
	require.Len(t, appendRecords, 1)
	require.Equal(t, "archive", appendRecords[0].Operation)
	require.Equal(t, "ABC001", appendRecords[0].Identity)
	require.Equal(t, originalTape.ID, appendRecords[0].MediaID)
	require.Empty(t, appendRecords[0].Error)
	require.FileExists(t, filepath.Join(archiveTapeDir, "ltfs.log"))
	require.FileExists(t, filepath.Join(archiveTapeDir, "ABC001.schema"))

	// Resolve the archived PNG's observed content identity before requesting its Preview.
	archivedImage, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/Archive/dataset/image.png")
	require.NoError(t, err)
	require.NotNil(t, archivedImage)
	imageDetail, err := filesClient.Get(ctx, &entity.GetFileRequest{Reference: &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: archivedImage.ID}}})
	require.NoError(t, err)
	require.NotNil(t, imageDetail.Detail.GetEntry())

	// Preview bytes use the served asset URL, the same path a browser rendering follows.
	preview, err := previewClient.Get(ctx, &entity.GetPreviewRequest{Signature: imageDetail.Detail.ContentSignature})
	require.NoError(t, err)
	require.Equal(t, entity.PreviewAvailability_PREVIEW_AVAILABILITY_READY, preview.Availability)
	thumbnail := ""
	for _, asset := range preview.Assets {
		if asset.Role == "thumbnail" {
			thumbnail = asset.Url
		}
	}
	require.NotEmpty(t, thumbnail)
	previewData := readHTTPContent(t, ctx, conn.url+thumbnail)
	require.NotEmpty(t, previewData)

	// Attach annotations through the public API before crossing the JSON Lines boundary.
	note := "LTFS JSONL round-trip"
	_, err = filesClient.UpdateMetadata(ctx, &entity.UpdateFilesMetadataRequest{
		References: []*entity.FileOperationRef{{Target: &entity.FileOperationRef_FileId{FileId: archivedImage.ID}}}, AddTags: []string{"archive", "preview"}, Note: &note,
	})
	require.NoError(t, err)

	// Transfer the complete metadata snapshot through the real CLI.
	snapshotPath := filepath.Join(root, "library.jsonl")
	_, err = conn.run(ctx, "library", "export", "--output", snapshotPath)
	require.NoError(t, err)
	_, err = conn.run(ctx, "library", "import", "--input", snapshotPath)
	require.NoError(t, err)

	// Verify annotations survived the complete public RPC and HTTP round trip.
	importedImage, err := filesClient.Get(ctx, &entity.GetFileRequest{Reference: &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: archivedImage.ID}}})
	require.NoError(t, err)
	require.Equal(t, note, importedImage.Detail.Organization.Note)
	require.Equal(t, []string{"archive", "preview"}, importedImage.Detail.Organization.Tags)

	// Re-import the same Library through the exact legacy whole-object backup shape.
	filePage, err := lib.ListAllFileRows(ctx, library.Root.ID, entity.FileScope_FILE_SCOPE_ALL, true, "")
	require.NoError(t, err)
	files := filePage.Files
	for index, file := range files {
		files[index], err = lib.GetFile(ctx, file.ID)
		require.NoError(t, err)
	}
	legacyFiles := make([]legacyFile, 0, len(files))
	for _, file := range files {
		legacyFiles = append(legacyFiles, legacyFile{ID: file.ID, ParentID: file.ParentID, Name: file.Name,
			Mode: file.Mode, ModTime: file.ModTime, Hash: file.Hash, Signature: file.Signature, Size: file.Size})
	}

	// Encode the retired JSON Tape shape from the current Media row for import compatibility.
	currentMedia, err := lib.GetMedia(ctx, originalTape.ID)
	require.NoError(t, err)
	profile := currentMedia.Profile.GetTape()
	require.NotNil(t, profile)
	tapes := []*legacyTape{{
		ID: currentMedia.ID, Barcode: currentMedia.Identity, Name: currentMedia.Name,
		SerialNumber: currentMedia.Profile.GetSerialNumber(), Encryption: profile.GetEncryptionKey(), Format: profile.FormatName(),
		CreateTime:    legacyFixtureTime(currentMedia.CreatedAtNS),
		CapacityBytes: currentMedia.CapacityBytes, WritenBytes: currentMedia.WrittenBytes,
	}}

	// Retain each physical copy's legacy owner while omitting modern LTFS extent metadata.
	var physicalPositions []*library.Position
	require.NoError(t, libraryDB.Where("is_dir = ?", false).Order("id").Find(&physicalPositions).Error)
	for _, position := range physicalPositions {
		require.NotEmpty(t, position.StorageOrder())
		require.NotNil(t, position.StorageMetadata)
		require.NotEmpty(t, position.StorageMetadata.GetLtfs().Extents)
	}
	legacyPositions := make([]legacyPosition, 0, len(physicalPositions))
	for _, position := range physicalPositions {
		owners, more, err := lib.ListContentDuplicates(ctx, position.Signature, 0, 2)
		require.NoError(t, err)
		require.False(t, more)
		require.Len(t, owners, 1, "the legacy fixture uses unambiguous distinct contents")
		legacyPositions = append(legacyPositions, legacyPosition{
			ID: position.ID, FileID: owners[0].ID, TapeID: position.MediaID, Path: position.Path,
			Mode: position.Mode, ModTime: legacyFixtureTime(position.MtimeNS),
			WriteTime: legacyFixtureTime(position.WrittenAtNS),
			Size:      position.Size, Hash: positionSHA256(position.Signature),
		})
	}
	legacyBackup, err := json.Marshal(legacyLibraryBackup{Files: legacyFiles, Tapes: tapes, Positions: legacyPositions})
	require.NoError(t, err)

	// Import into a separate Library with production Settings definitions and no Preview manager.
	legacyDB, err := resource.OpenSQLite(filepath.Join(root, "legacy-import.db"))
	require.NoError(t, err)
	legacySettings := settingspkg.New(legacyDB, previewDefinition)
	legacyLibrary := library.NewWithSettings(legacyDB, legacySettings.LibraryReader)
	require.NoError(t, legacyLibrary.AutoMigrate())
	require.NoError(t, legacySettings.AutoMigrate())
	legacyWork := filepath.Join(root, "legacy-work")
	require.NoError(t, legacyLibrary.PrepareTemporary(legacyWork))
	legacyExecutor := executor.New(legacyDB, legacyLibrary, legacySettings, nil, executor.Paths{Work: legacyWork}, executor.Scripts{}, nil)
	require.NoError(t, legacyExecutor.AutoMigrate())
	legacyCLI := serveCLI(t, apis.New(legacyLibrary, legacyExecutor, legacySettings), legacyExecutor)
	legacyPath := filepath.Join(root, "legacy-library.json")
	require.NoError(t, os.WriteFile(legacyPath, legacyBackup, 0o600))
	_, err = legacyCLI.run(ctx, "library", "import", "--input", legacyPath)
	require.NoError(t, err)
	rootPositions, _, err := legacyLibrary.ListPositionsPage(ctx, tapes[0].ID, "", "", 1000)
	require.NoError(t, err)
	require.NotEmpty(t, rootPositions)
	for _, position := range rootPositions {
		require.True(t, position.IsDir)
	}
	legacyMedia, err := legacyLibrary.GetMedia(ctx, tapes[0].ID)
	require.NoError(t, err)
	require.NotNil(t, legacyMedia.Profile.GetTape().GetLtfs())

	// Restore the archived directory from the same virtual cartridge through a second Job.
	directory, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/Archive/dataset")
	require.NoError(t, err)
	require.NotNil(t, directory)
	restored, err := restoreClient.Create(ctx, &entity.CreateRestoreJobRequest{
		Spec: &entity.RestoreJobSpec{Destination: restoreDestination(t, ctx, conn, paths.Target), Selections: librarySelections(directory.ID, appendedFile.ID)},
	})
	require.NoError(t, err)
	restoreID := restored.Job.Id
	waitForReadyJob(t, ctx, jobClient, restoreID)
	_, err = restoreClient.RestoreMedia(ctx, &entity.RestoreMediaRequest{
		Id: restoreID, Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: device},
	})
	require.NoError(t, err)
	waitForCompletedJob(t, ctx, jobClient, restoreID)
	require.FileExists(t, filepath.Join(paths.Work, "jobs", fmt.Sprint(restoreID), "tapes", "ABC001", "ltfs.log"))
	for name, expected := range fixtures {
		restoredPath := filepath.Join(paths.Target, "Unforged", "Archive", "dataset", name)
		actual, err := os.ReadFile(restoredPath)
		require.NoError(t, err)
		require.Equal(t, expected, actual)
		require.Equal(t, sha256.Sum256(expected), sha256.Sum256(actual))
		cached, hit, readErr := signature.ReadCached(restoredPath)
		require.NoError(t, readErr)
		require.True(t, hit, restoredPath)
		wantSum := sha256.Sum256(expected)
		require.Equal(t, wantSum[:], cached.SHA256)
	}
	actualAppend, err := os.ReadFile(filepath.Join(paths.Target, "Unforged", "Archive", "additional", "appended.bin"))
	require.NoError(t, err)
	require.Equal(t, appendedContent, actualAppend)

	// Read the complete recorded cartridge through the public Media Scan before reuse; a Tape is always read completely.
	verified := new(entity.CreateScanJobResponse)
	cliResult(t, ctx, conn, verified, "scan", "media", "--device", device)
	verifyID := verified.Job.Id
	waitCLIJob(t, ctx, conn, verifyID, false)
	verifyProgress := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, verifyProgress, "job", "progress", decimal(verifyID))
	require.EqualValues(t, len(fixtures)+1, verifyProgress.MatchedCount)
	require.Equal(t, verifyProgress.Progress.TotalFileCount, verifyProgress.Progress.CopiedFileCount)
	require.Zero(t, verifyProgress.DamagedCount)
	require.Zero(t, verifyProgress.MissingCount)
	require.Zero(t, verifyProgress.UnreadableCount)
	require.Zero(t, verifyProgress.UnverifiableCount)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_TAPE, verifyProgress.MediaKind)
	require.Equal(t, originalTape.ID, verifyProgress.MediaId)
	require.EqualValues(t, len(fixtures)+1, verifyProgress.UnchangedCount)
	// The Scan applied its result: every copy is recorded healthy.
	var verifiedCount int
	var afterEntry string
	for {
		page := new(entity.ListScanJobEntriesResponse)
		cliResult(t, ctx, conn, page, "scan", "results", decimal(verifyID), "--limit", "2", "--cursor", afterEntry)
		for _, entry := range page.Entries {
			require.Greater(t, entry.Id, int64(0))
			require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, entry.Finding)
			require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, entry.Change)
			require.NotEmpty(t, entry.Signature)
			require.Equal(t, entry.Signature, entry.GetBefore().GetSignature())
			require.Equal(t, entry.SizeBytes, entry.GetBefore().GetSizeBytes())
			require.Positive(t, entry.CheckedAtNs)
			copies := new(entity.ListContentCopiesResponse)
			cliResult(t, ctx, conn, copies, "files", "copies", "--signature", hex.EncodeToString(entry.Signature))
			require.Len(t, copies.Positions, 1)
			require.Equal(t, entry.PositionId, copies.Positions[0].Id)
			require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, copies.Positions[0].Health)
			require.Equal(t, verifyID, copies.Positions[0].HealthJobId)
			verifiedCount++
			afterEntry = strconv.FormatInt(entry.Id, 10)
		}
		if !page.HasMore {
			break
		}
	}
	require.Equal(t, len(fixtures)+1, verifiedCount)
	requireDeviceReleased(t, exe, device)

	// Delete the old Media metadata explicitly, then format the same physical barcode.
	replacementContent := []byte("replacement tape fixture")
	require.NoError(t, os.WriteFile(filepath.Join(paths.Source, "replacement.bin"), replacementContent, 0o644))
	overwritten, err := archiveClient.Create(ctx, &entity.CreateArchiveJobRequest{
		Spec: &entity.ArchiveJobSpec{Selections: indexedSelections(t, ctx, conn, paths.Source, "replacement.bin")},
	})
	require.NoError(t, err)
	overwriteArchiveID := overwritten.Job.Id
	waitForReadyJob(t, ctx, jobClient, overwriteArchiveID)
	_, err = mediaClient.Delete(ctx, &entity.DeleteMediaRequest{Ids: []int64{originalTape.ID}})
	require.NoError(t, err)
	_, err = archiveClient.WriteMedia(ctx, &entity.WriteArchiveMediaRequest{
		Id:     overwriteArchiveID,
		Target: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: device, Identity: "ABC001", Name: "Replacement tape", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Profile: entity.NewTapeProfile(nil, "")},
	})
	require.NoError(t, err)
	waitForCompletedJob(t, ctx, jobClient, overwriteArchiveID)
	replacementTape, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_TAPE, "ABC001")
	require.NoError(t, err)
	require.NotNil(t, replacementTape)
	require.NotEqual(t, originalTape.ID, replacementTape.ID)
	require.NotNil(t, replacementTape.Profile.GetTape().GetLtfs())
	replacementStats, err := lib.GetMediaStats(ctx, replacementTape.ID)
	require.NoError(t, err)
	require.Equal(t, int64(1), replacementStats.FileCount)
	requireUnknownTapeWrites(t, ctx, mediaClient, paths.Work, replacementTape.ID, overwriteArchiveID)
	oldLogicalFile, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/Archive/dataset/image.png")
	require.NoError(t, err)
	require.NotNil(t, oldLogicalFile)

	// Exercise API cleanup only after both durable results have been verified.
	_, err = jobClient.Delete(ctx, &entity.DeleteJobsRequest{Ids: []int64{
		archiveID, previewID, appendArchiveID, restoreID, verifyID, overwriteArchiveID,
	}})
	require.NoError(t, err)
	listed, err := jobClient.List(ctx, &entity.ListJobsRequest{Filter: &entity.JobFilter{}})
	require.NoError(t, err)
	var scans []int64
	for _, job := range listed.Jobs {
		require.Equal(t, entity.JobKind_JOB_KIND_SCAN, job.Kind)
		scans = append(scans, job.Id)
	}
	_, err = jobClient.Delete(ctx, &entity.DeleteJobsRequest{Ids: scans})
	require.NoError(t, err)
}

// legacyFixtureTime keeps the frozen v0 JSON fixture's source shape and zero sentinel.
func legacyFixtureTime(stamp int64) time.Time {
	if stamp == 0 {
		return time.Time{}
	}
	return time.Unix(0, stamp).UTC()
}

func testScript(t *testing.T, name string) string {
	t.Helper()
	working, err := os.Getwd()
	require.NoError(t, err)
	filename := filepath.Join(working, "testdata", name)
	require.FileExists(t, filename)
	return filename
}

func waitForCompletedJob(t *testing.T, ctx context.Context, client entity.JobServiceClient, id int64) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	// A stopped PENDING attempt is a failed E2E run; include its durable log in the failure.
	for {
		reply, err := client.Get(ctx, &entity.GetJobRequest{Id: id})
		require.NoError(t, err)
		job := reply.Job
		if job.Status == entity.JobStatus_JOB_STATUS_COMPLETED {
			return
		}
		// An idle Job reports no phase; every working phase, including QUEUED, keeps waiting.
		if job.Phase == entity.JobPhase_JOB_PHASE_UNSPECIFIED {
			t.Fatalf("job %d stopped at %s:\n%s", id, job.Status, jobLogText(t, client, id))
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForReadyJob(t *testing.T, ctx context.Context, client entity.JobServiceClient, id int64) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		reply, err := client.Get(ctx, &entity.GetJobRequest{Id: id})
		require.NoError(t, err)
		job := reply.Job
		if job.Status == entity.JobStatus_JOB_STATUS_READY && job.Phase == entity.JobPhase_JOB_PHASE_UNSPECIFIED {
			return
		}
		if job.Status == entity.JobStatus_JOB_STATUS_FAILED {
			t.Fatalf("job %d stopped while indexing:\n%s", id, jobLogText(t, client, id))
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

// deviceSummary returns the listing entry of one configured device; ListDevices reports every configured entry.
func deviceSummary(t *testing.T, exe *executor.Executor, device string) *entity.DeviceSummary {
	t.Helper()
	for _, summary := range exe.ListDevices() {
		if summary.Device == device {
			return summary
		}
	}
	require.FailNow(t, "device is not listed", device)
	return nil
}

func requireDeviceReleased(t *testing.T, exe *executor.Executor, device string) {
	t.Helper()
	require.False(t, deviceSummary(t, exe, device).Busy, "the attempt released the device")
}

// requireDeviceRetained expects the drive whose unmount script failed to stay unavailable for investigation.
func requireDeviceRetained(t *testing.T, exe *executor.Executor, device string) {
	t.Helper()
	summary := deviceSummary(t, exe, device)
	require.True(t, summary.Busy, "a failed unmount retains the device")
	require.Equal(t, "YATM could not release this device after a failure. Check the device. Then restart the service.", summary.Detail)
}

func positionSHA256(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}

// mediaRecord is one line of a Job's media.jsonl.
type mediaRecord struct {
	Operation string `json:"operation"`
	Kind      string `json:"kind"`
	Identity  string `json:"identity"`
	MediaID   int64  `json:"media_id"`
	Mode      string `json:"mode"`
	FileCount int64  `json:"file_count"`
	Bytes     int64  `json:"bytes"`
	Error     string `json:"error"`
}

// requireUnknownTapeWrites checks the write records of a Tape in the file backend, one per Job and newest first: it
// is no drive, so what it does not count stays unknown and the Job log says so.
func requireUnknownTapeWrites(t *testing.T, ctx context.Context, client entity.MediaServiceClient, work string, mediaID int64, jobIDs ...int64) {
	t.Helper()
	reply, err := client.ListTapeWrites(ctx, &entity.ListTapeWritesRequest{Id: mediaID})
	require.NoError(t, err)
	require.Len(t, reply.Reports, len(jobIDs))
	for index, report := range reply.Reports {
		require.Equal(t, jobIDs[index], report.Write.JobId)
		require.Equal(t, entity.TapeWriteQuality_TAPE_WRITE_QUALITY_UNKNOWN, report.Quality, "%v", report)
		require.Nil(t, report.RewrittenPercent)
		log, err := os.ReadFile(filepath.Join(work, "jobs", fmt.Sprint(jobIDs[index]), "job.log"))
		require.NoError(t, err)
		require.Contains(t, string(log), "Tape write ended; the drive did not report every value")
		t.Logf("write record of the file backend: %v", report.Write)
	}
}

// readMediaRecords returns the lines of the Job's media.jsonl.
func readMediaRecords(t *testing.T, work string, jobID int64) []mediaRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(work, "jobs", fmt.Sprint(jobID), "media.jsonl"))
	require.NoError(t, err)
	var records []mediaRecord
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var record mediaRecord
		require.NoError(t, json.Unmarshal([]byte(line), &record), line)
		records = append(records, record)
	}
	return records
}
