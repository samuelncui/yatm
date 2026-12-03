package demo

import (
	"bytes"
	"context"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/config"
	discdevice "github.com/samuelncui/yatm/internal/device/disc"
	"github.com/samuelncui/yatm/internal/executor"
	archivejob "github.com/samuelncui/yatm/internal/executor/archive"
	restorejob "github.com/samuelncui/yatm/internal/executor/restore"
	scanjob "github.com/samuelncui/yatm/internal/executor/scan"
	"github.com/samuelncui/yatm/internal/library"
	previewpkg "github.com/samuelncui/yatm/internal/preview"
	"github.com/samuelncui/yatm/internal/resource"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPrepareCreatesOperableReviewFixture(t *testing.T) {
	// Create the complete fixture in a disposable path accepted by the safety boundary.
	t.Setenv("PATH", t.TempDir())
	root := filepath.Join(t.TempDir(), "yatm-demo-test")
	err := Prepare(context.Background(), Options{
		Root: root, Listen: "127.0.0.1:18080", Reset: true,
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(root, "config.yaml"))
	require.FileExists(t, filepath.Join(root, "read-info.sh"))

	// Verify the Volumes live on made-up Hard disks of the stand-in scripts; the offline one has none.
	require.DirExists(t, filepath.Join(root, "disks", "ata-REVIEW_HDD_001", "data"))
	require.DirExists(t, filepath.Join(root, "disks", "ata-REVIEW_SMR_001", "data"))
	require.NoDirExists(t, filepath.Join(root, "volumes"))

	// The served configuration names the same stand-in scripts, and the review server offers the disks.
	conf, err := config.Load(filepath.Join(root, "config.yaml"))
	require.NoError(t, err)
	require.FileExists(t, conf.Scripts.VolumeInfo)
	require.Len(t, conf.Scripts.VolumeGroups, 1)
	require.FileExists(t, conf.Scripts.VolumeGroups[0].Mount)
	listed, err := Disks().List(context.Background())
	require.NoError(t, err)
	require.Len(t, listed, 4)

	// Verify annotations and the large result set used for search pagination.
	db, err := resource.OpenSQLite(filepath.Join(root, databaseName))
	require.NoError(t, err)
	requireTableCount(t, db, library.ModelMedia, 6)
	requireTableCount(t, db, library.ModelFile, 371)
	requireTableCount(t, db, library.ModelFileTag, 345)
	requireTableCount(t, db, executor.ModelJob, 12)

	// The fixture contains only background workflows; ordinary file edits are request-bound.
	var unsupportedJobs int64
	require.NoError(t, db.Model(executor.ModelJob).Where("kind NOT IN ?", []entity.JobKind{
		entity.JobKind_JOB_KIND_ARCHIVE, entity.JobKind_JOB_KIND_RESTORE, entity.JobKind_JOB_KIND_SCAN,
	}).Count(&unsupportedJobs).Error)
	require.Zero(t, unsupportedJobs)
	requireTableCount(t, db, &library.Location{}, 5)

	// Curated Files retain independent organization and annotations.
	appSettings := settingspkg.New(db, settingspkg.PreviewDefinition{})
	lib := library.NewWithSettings(db, appSettings.LibraryReader)
	require.NoError(t, lib.PrepareTemporary(filepath.Join(root, "work")))
	budget, err := lib.GetByPath(context.Background(), library.Root.ID, "Projects/aurora/budget.csv")
	require.NoError(t, err)
	require.Equal(t, "Draft budget; finance review is still pending.", budget.Note)
	tags, err := lib.MGetFileTags(context.Background(), budget.ID)
	require.NoError(t, err)
	require.Equal(t, []string{"confidential", "finance", "project"}, tags[budget.ID])

	// The tar Tape keeps its profile and member locators while its inventory awaits Add.
	tarTape, err := lib.GetMediaByIdentity(context.Background(), entity.MediaKind_MEDIA_KIND_TAPE, TarTapeBarcode)
	require.NoError(t, err)
	require.Equal(t, entity.TapeFormatTarPAXV1, tarTape.Profile.GetTape().FormatName())
	require.Equal(t, entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, tarTape.Profile.GetTape().GetTar().GetRecordMode())
	tarPositions, err := lib.ListMediaFilePositions(context.Background(), tarTape.ID, "", 3)
	require.NoError(t, err)
	require.Len(t, tarPositions, 2)
	require.EqualValues(t, 1024, tarPositions[1].StorageMetadata.GetTar().OffsetBytes)
	tarDirectory, err := lib.GetByPath(context.Background(), library.Root.ID, "Unforged/"+TarTapeBarcode)
	require.NoError(t, err)
	require.Nil(t, tarDirectory)

	requireReviewDisc(t, lib)

	// Saved image revisions and the video expose the standard Preview roles.
	previewFile, err := lib.GetByPath(context.Background(), library.Root.ID, "Photos/archive-room.png")
	require.NoError(t, err)
	previews, err := previewpkg.New(previewpkg.Config{Root: filepath.Join(root, "previews")}, filepath.Join(root, "work"))
	require.NoError(t, err)
	manifest, err := previews.Manifest(previewFile.Signature)
	require.NoError(t, err)
	require.Equal(t, "thumbnail", manifest.Assets[0].Role)
	requireReviewImageVersions(t, lib, previews, root, previewFile.ID)
	videoFile, err := lib.GetByPath(context.Background(), library.Root.ID, "Photos/"+demoVideoName)
	require.NoError(t, err)
	videoManifest, err := previews.Manifest(videoFile.Signature)
	require.NoError(t, err)
	roles := make([]string, 0, len(videoManifest.Assets))
	for _, asset := range videoManifest.Assets {
		roles = append(roles, asset.Role)
	}
	require.Equal(t, []string{"poster", "timeline", "timeline-map"}, roles)
	require.Equal(t, demoVideoCredit, videoFile.Note)
	requireBundledVideoPreviews(t, previews, videoFile.Signature)
	videoOriginal, err := lib.GetByPath(context.Background(), library.Root.ID, "Unforged/Incoming/Camera A/"+demoVideoName)
	require.NoError(t, err)
	require.Equal(t, demoVideoCredit, videoOriginal.Note)
	require.Equal(t, videoFile.Signature, videoOriginal.Signature)
	videoSource, err := os.ReadFile(filepath.Join(
		root, "source", "Incoming Review", "Camera A", demoVideoName,
	))
	require.NoError(t, err)
	require.Equal(t, bundledVideo, videoSource)
	require.GreaterOrEqual(t, len(videoSource), 8)
	require.Equal(t, []byte("ftyp"), videoSource[4:8])
	// Keep both search pages available for testing refresh without collapsing the loaded window.
	var invoices int64
	require.NoError(t, db.Model(library.ModelFileTag).Where("tag = ?", "invoice").Count(&invoices).Error)
	require.Equal(t, int64(101), invoices)
	firstPage, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, "tag:invoice", "", 100)
	require.NoError(t, err)
	require.Len(t, firstPage.Files, 100)
	require.NotEmpty(t, firstPage.NextCursor)
	secondPage, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, "tag:invoice", firstPage.NextCursor, 100)
	require.NoError(t, err)
	require.Len(t, secondPage.Files, 1)
	require.Empty(t, secondPage.NextCursor)

	// Verify every pending workflow contains actionable manifest rows.
	archiveDB := openReviewJobDB(t, db, root, entity.JobKind_JOB_KIND_ARCHIVE)
	requireTableCount(t, archiveDB, &archivejob.Item{}, 4)
	restoreDB := openReviewJobDB(t, db, root, entity.JobKind_JOB_KIND_RESTORE, entity.JobStatus_JOB_STATUS_READY)
	var restoreFiles int64
	require.NoError(t, restoreDB.Model(&restorejob.File{}).Distinct("file_id").Count(&restoreFiles).Error)
	require.Equal(t, int64(3), restoreFiles)

	// Single-file recovery publishes an observed path without claiming a complete Location scan.
	var destination library.Location
	require.NoError(t, db.Where("name = ?", "Restored files").First(&destination).Error)
	require.True(t, destination.RestoreTarget)
	var recovered library.FileLocation
	require.NoError(t, db.Where("location_id = ?", destination.ID).First(&recovered).Error)
	require.Equal(t, "Recovered sample/Research/query-examples.txt", recovered.Path)
	recoveryDB := openReviewJobDB(t, db, root, entity.JobKind_JOB_KIND_RESTORE, entity.JobStatus_JOB_STATUS_COMPLETED)
	var recovery restorejob.File
	require.NoError(t, recoveryDB.Where("result_completed = ?", true).First(&recovery).Error)
	require.True(t, recovery.ResultLinked)
	require.Equal(t, recovered.FileID, recovery.ResultDetail.GetResultFileId())
	require.False(t, db.Migrator().HasTable("restore_results"))

	// An applied Media Scan records real damage and a missing copy while keeping their records, beside
	// healthy copies.
	verifyDB := openReviewScanDB(t, db, root, func(spec *entity.ScanJobSpec) bool {
		return spec.GetTarget().GetKind() == entity.MediaKind_MEDIA_KIND_VOLUME
	}, entity.JobStatus_JOB_STATUS_COMPLETED)
	for _, change := range []entity.ScanChange{entity.ScanChange_SCAN_CHANGE_CHANGED, entity.ScanChange_SCAN_CHANGE_REMOVED} {
		var count int64
		require.NoError(t, verifyDB.Model(&scanjob.Entry{}).Where("matched_change = ?", change).Count(&count).Error)
		require.EqualValues(t, 2, count, change.String())
	}
	for path, health := range map[string]entity.PositionHealth{
		"featured/photos/location-notes.txt":     entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		"featured/documents/vendor-contract.txt": entity.PositionHealth_POSITION_HEALTH_MISSING,
	} {
		var position library.Position
		require.NoError(t, db.Where("path = ? AND is_dir = ?", path, false).First(&position).Error)
		require.Equal(t, health, position.HealthStatus, path)
	}
	var healthy int64
	require.NoError(t, db.Model(&library.Position{}).Where("health_status = ?", entity.PositionHealth_POSITION_HEALTH_HEALTHY).Count(&healthy).Error)
	require.Positive(t, healthy)

	// A Media Scan's result waits, unapplied, for review.
	scanDB := openReviewScanDB(t, db, root, func(spec *entity.ScanJobSpec) bool {
		return spec.GetTarget().GetKind() == entity.MediaKind_MEDIA_KIND_VOLUME
	}, entity.JobStatus_JOB_STATUS_READY)
	scanRecord := new(executor.JobRecord)
	require.NoError(t, scanDB.First(scanRecord, 1).Error)
	require.NotNil(t, scanRecord.LatestAttemptStartedAtNS)
	require.NotNil(t, scanRecord.LatestAttemptFinishedAtNS)
	require.GreaterOrEqual(t, *scanRecord.LatestAttemptFinishedAtNS, *scanRecord.LatestAttemptStartedAtNS)
	require.Equal(t, entity.JobStatus_JOB_STATUS_READY, scanRecord.Status)
	changes := map[entity.ScanChange]int64{}
	for _, change := range []entity.ScanChange{
		entity.ScanChange_SCAN_CHANGE_ADDED,
		entity.ScanChange_SCAN_CHANGE_CHANGED,
		entity.ScanChange_SCAN_CHANGE_REMOVED,
	} {
		var count int64
		require.NoError(t, scanDB.Model(&scanjob.Entry{}).Where("matched_change = ?", change).Count(&count).Error)
		changes[change] = count
	}
	// It follows the applied integrity check, whose damaged and missing copies keep their records.
	require.Equal(t, map[entity.ScanChange]int64{
		entity.ScanChange_SCAN_CHANGE_ADDED:   0,
		entity.ScanChange_SCAN_CHANGE_CHANGED: 2,
		entity.ScanChange_SCAN_CHANGE_REMOVED: 2,
	}, changes)
	var likelyDamaged int64
	require.NoError(t, scanDB.Model(&scanjob.Entry{}).Where("matched_finding = ?", entity.ScanFinding_SCAN_FINDING_MISMATCH).Count(&likelyDamaged).Error)
	previewDB := openReviewScanDB(t, db, root, func(spec *entity.ScanJobSpec) bool {
		return spec.PreviewPolicy != entity.PreviewPolicy_PREVIEW_POLICY_NONE
	}, entity.JobStatus_JOB_STATUS_COMPLETED)

	// A successful Preview is not recorded per entry: the content-addressed store holds the bundles
	// that the entries with a content identity resolve to.
	store, err := newPreviewManager(root, filepath.Join(root, "work"), false)
	require.NoError(t, err)
	var previewEntries []*scanjob.Entry
	require.NoError(t, previewDB.Where("length(observed_signature) > 0").Find(&previewEntries).Error)
	readyPreviews := 0
	for _, entry := range previewEntries {
		exists, err := store.Exists(entry.ObservedSignature)
		require.NoError(t, err)
		if exists {
			readyPreviews++
		}
	}
	require.Equal(t, 2, readyPreviews)
	previewConfig := new(scanjob.Config)
	require.NoError(t, previewDB.First(previewConfig, 1).Error)
	require.NotNil(t, previewConfig.Spec)
	require.Equal(t, entity.PreviewPolicy_PREVIEW_POLICY_REGENERATE_ALL, previewConfig.Spec.PreviewPolicy)
	previewRecord := new(executor.JobRecord)
	require.NoError(t, previewDB.First(previewRecord, 1).Error)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, previewRecord.Status)

	// Locations distinguish a completed Scan from actual filesystem availability.
	var locations []*library.Location
	require.NoError(t, db.Order("id").Find(&locations).Error)
	require.ElementsMatch(t, []string{"Documents", "Unavailable originals", "Shared files", "Incoming", "Restored files"},
		[]string{locations[0].Name, locations[1].Name, locations[2].Name, locations[3].Name, locations[4].Name})
	documents, unavailable := locations[0], locations[1]
	require.NoDirExists(t, unavailable.RootPath)
	require.DirExists(t, documents.RootPath)
	requireReviewJobLinks(t, db, root, locations)

	// Scan exposes one actionable Job error, and a readable sibling is not partially published.
	failedDB := openReviewScanDB(t, db, root, func(spec *entity.ScanJobSpec) bool {
		return len(spec.Selections) > 0 && spec.Selections[0].GetLocation().GetLocationId() == documents.ID
	}, entity.JobStatus_JOB_STATUS_FAILED)
	var failedRecord executor.JobRecord
	require.NoError(t, failedDB.First(&failedRecord, 1).Error)
	require.Contains(t, failedRecord.Error, "reconnected.txt")
	retainedRows, err := lib.LocationOriginalsPage(context.Background(), documents.ID, "", 100)
	require.NoError(t, err)
	for _, row := range retainedRows {
		require.NotEqual(t, "ready.txt", row.Path)
		require.NotEqual(t, "reconnected.txt", row.Path)
	}
	require.FileExists(t, filepath.Join(documents.RootPath, "ready.txt"))
	require.FileExists(t, filepath.Join(documents.RootPath, "reconnected.txt"))
	for _, name := range []string{"scopes", "observations", "originals"} {
		require.False(t, failedDB.Migrator().HasTable(name))
	}

	// Live browsing adds neither a new arrival nor an empty directory to the Library.
	indexed, err := lib.LocationOriginalsPage(context.Background(), documents.ID, "", 100)
	require.NoError(t, err)
	require.Len(t, indexed, 6)
	require.FileExists(t, filepath.Join(documents.RootPath, "new-arrival.txt"))
	require.DirExists(t, filepath.Join(documents.RootPath, "Empty folder"))
	unadmitted, err := lib.GetByPath(context.Background(), library.Root.ID, "Unforged/Documents/new-arrival.txt")
	require.NoError(t, err)
	require.Nil(t, unadmitted)

	// Unarchived current text keeps its identity, annotations and three dated saved versions.
	current, err := lib.GetByPath(context.Background(), library.Root.ID, "Unforged/Documents/mutable.txt")
	require.NoError(t, err)
	require.NotEmpty(t, current.Note)
	original, err := readOriginal(context.Background(), lib, current.ID)
	require.NoError(t, err)
	require.NotNil(t, original)
	latest, err := lib.LatestFileVersion(context.Background(), current.ID)
	require.NoError(t, err)
	require.NotNil(t, latest)
	require.NotEqual(t, original.Signature, latest.Signature)
	facts, err := lib.ReadFileFacts(context.Background(), []int64{current.ID}, false, true)
	require.NoError(t, err)
	require.False(t, facts[current.ID].CurrentCopies)
	requireDatedRestoreFixtures(t, lib, current.ID, previewFile.ID)
	extra, err := lib.GetByPath(context.Background(), library.Root.ID, "Unforged/Documents/mutable (1).txt")
	require.NoError(t, err)
	require.Nil(t, extra)

	// Unknown content remains unsigned, while known coverage supplies a version without another copy.
	unknown, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, "has:unknown", "", 100)
	require.NoError(t, err)
	require.Len(t, unknown.Files, 1)
	require.Equal(t, "notes.txt", unknown.Files[0].Name)
	page, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, "name:handbook.md AND has:original AND has:archive", "", 100)
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	require.Equal(t, "handbook.md", page.Files[0].Name)
	versions, _, err := lib.ListFileVersions(context.Background(), page.Files[0].ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1, "known archived content is a saved version without another physical copy")
	require.Equal(t, page.Files[0].ID, versions[0].FileID)
	require.NotNil(t, versions[0].FirstArchivedAtNS)
	covered, _, err := lib.ListContentCopies(context.Background(), versions[0].Signature, 0, 10)
	require.NoError(t, err)
	require.Len(t, covered, 1)

	// The product review tag works through the same quoted simple query used by the frontend.
	review, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, `(name:"archive-review" OR tag:"archive-review" OR note:"archive-review")`, "", 100)
	require.NoError(t, err)
	require.Len(t, review.Files, 5)
	needsArchive, err := lib.ListFileRows(context.Background(), 0, entity.FileScope_FILE_SCOPE_ALL, true, `(tag:"archive-review") AND (has:original AND NOT has:unknown AND NOT has:archive)`, "", 100)
	require.NoError(t, err)
	require.Len(t, needsArchive.Files, 3,
		"unavailable originals remain indexed and unknown content is not classified as needing Archive")

	// Duplicate search compares published originals across Locations even when one root is unavailable.
	requireReviewDuplicates(t, lib, appSettings, documents.ID, unavailable.ID)
	requireReviewIdenticalHistory(t, lib)
	requireReviewIdenticalPaging(t, lib)
	facts, err = lib.ReadFileFacts(context.Background(), []int64{current.ID, page.Files[0].ID, unknown.Files[0].ID}, false, true)
	require.NoError(t, err)
	require.True(t, facts[current.ID].HasVersions)
	require.False(t, facts[current.ID].CurrentCopies)
	require.True(t, facts[page.Files[0].ID].CurrentCopies)
	require.Nil(t, facts[unknown.Files[0].ID].Original.Signature)
	requireReviewVersionHistory(t, lib, root, current.ID, budget.ID)

	requireReviewTrash(t, lib)

	// Exercise the normal Trash allocation without colliding with the visible dot-directory fixture.
	require.NoError(t, trashFile(context.Background(), lib, filepath.Join(root, "work"), budget.ID))
	parents, err := lib.ReadFileAncestors(context.Background(), budget.ID)
	require.NoError(t, err)
	require.NotEmpty(t, parents)
	require.Equal(t, int64(library.TrashFileID), parents[0].ID)
	dotDirectory, err := lib.GetByPath(context.Background(), library.Root.ID, ".review")
	require.NoError(t, err)
	require.NotNil(t, dotDirectory)

	// Verify reuse preserves reviewer-created runtime files and Library edits.
	reviewerFile := filepath.Join(root, "target", "reviewer-created.txt")
	require.NoError(t, os.WriteFile(reviewerFile, []byte("keep"), 0o644))
	require.NoError(t, Prepare(context.Background(), Options{Root: root, Listen: "127.0.0.1:18080"}))
	require.FileExists(t, reviewerFile)
	parents, err = lib.ReadFileAncestors(context.Background(), budget.ID)
	require.NoError(t, err)
	require.Equal(t, int64(library.TrashFileID), parents[0].ID)

	// The waiting Media Scan is the Volume's last, so its result still applies to the Library.
	paths, err := createLayout(root)
	require.NoError(t, err)
	exe := executor.New(db, lib, appSettings, nil, paths, executor.Scripts{}, nil)
	require.NoError(t, exe.AutoMigrate())
	apply := &entity.ApplyScanJobRequest{Id: readyVolumeScanID(t, db, root),
		Changed: entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED, Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_MARK_MISSING}
	if likelyDamaged > 0 {
		apply.LikelyDamaged = entity.ScanContentChoice_SCAN_CONTENT_CHOICE_MARK_DAMAGED
	}
	if changes[entity.ScanChange_SCAN_CHANGE_CHANGED] == likelyDamaged {
		apply.Changed = entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED
	}
	require.NoError(t, scanjob.Apply(context.Background(), exe, apply))
	require.NoError(t, waitForStatus(context.Background(), exe, apply.Id, entity.JobStatus_JOB_STATUS_COMPLETED))
}

// readyVolumeScanID finds the Media Scan of a Volume whose result waits in READY.
func readyVolumeScanID(t *testing.T, catalog *gorm.DB, root string) int64 {
	t.Helper()
	var jobs []struct{ ID int64 }
	require.NoError(t, catalog.Table("jobs").Where("deleted_at_ns = 0 AND kind = ?", entity.JobKind_JOB_KIND_SCAN).Find(&jobs).Error)
	for _, job := range jobs {
		db := openJobDB(t, root, job.ID)
		var config scanjob.Config
		require.NoError(t, db.First(&config, 1).Error)
		var record executor.JobRecord
		require.NoError(t, db.First(&record, 1).Error)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
		if record.Status == entity.JobStatus_JOB_STATUS_READY && config.Spec.GetTarget().GetKind() == entity.MediaKind_MEDIA_KIND_VOLUME {
			return job.ID
		}
	}
	t.Fatal("Demo has no waiting Media Scan of a Volume")
	return 0
}

func requireReviewJobLinks(t *testing.T, db *gorm.DB, root string, locations []*library.Location) {
	t.Helper()
	// Location navigation and copy-health results must still resolve after setup Job deletion.
	var ids []int64
	var positions []*library.Position
	require.NoError(t, db.Select("id", "health_detail").Find(&positions).Error)
	for _, position := range positions {
		ids = append(ids, position.HealthDetail.GetJobId())
	}
	for _, id := range ids {
		if id == 0 {
			continue
		}
		var count int64
		require.NoError(t, db.Model(executor.ModelJob).Where("id = ?", id).Count(&count).Error)
		require.EqualValues(t, 1, count, "referenced Job %d was deleted", id)
		require.FileExists(t, filepath.Join(root, "work", "jobs", strconv.FormatInt(id, 10), "state.db"))
	}
}

func requireReviewIdenticalHistory(t *testing.T, lib *library.Library) {
	// A retained unavailable original still participates through recorded current and saved evidence.
	t.Helper()
	ctx := context.Background()
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, library.IdenticalScope{Source: library.IdenticalLibrary})
	require.NoError(t, err)
	defer snapshot.Close()
	groups := identicalGroups(t, snapshot)
	var history *library.IdenticalGroup
	for index := range groups {
		group := &groups[index]
		if group.Count == 3 && group.Name == "a.txt" {
			history = group
		}
	}
	require.NotNil(t, history)

	// Saved evidence connects different current contents and keeps the unavailable member.
	members, err := snapshot.Members(history.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, members.Members, 3)
	originals := make(map[string]*library.FileLocation, len(members.Members))
	for _, member := range members.Members {
		require.NotEmpty(t, member.Evidence)
		require.NotNil(t, member.Original)
		originals[member.Name] = member.Original
	}
	require.Contains(t, originals, "a.txt")
	require.Contains(t, originals, "b.txt")
	require.Contains(t, originals, "c.txt")
	require.Greater(t, originals["a.txt"].Size, originals["b.txt"].Size)
	require.NotEqual(t, originals["a.txt"].Signature, originals["b.txt"].Signature)
	require.NotEqual(t, originals["b.txt"].Signature, originals["c.txt"].Signature)

	// Removing a saved version remains an independent action from deleting archive bytes.
	file, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/Shared files/a.txt")
	require.NoError(t, err)
	versions, _, err := lib.ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1, "the Demo exposes a removable saved-version record without deleting archive bytes")
}

func requireReviewIdenticalPaging(t *testing.T, lib *library.Library) {
	// One operable Location supplies a group spanning pages and a few independently removable groups.
	t.Helper()
	ctx := context.Background()
	shared, err := lib.GetByPath(ctx, library.Root.ID, "Unforged/Shared files/Large group/.member-000.txt")
	require.NoError(t, err)
	require.NotNil(t, shared)
	original, err := readOriginal(ctx, lib, shared.ID)
	require.NoError(t, err)
	require.NotNil(t, original)
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, library.IdenticalScope{
		Source: library.IdenticalLocations,
		Roots:  []library.IdenticalRoot{{LocationID: original.LocationID}},
	})
	require.NoError(t, err)
	defer snapshot.Close()
	require.EqualValues(t, 6, snapshot.GroupCount)
	require.EqualValues(t, 220, snapshot.AllRows)
	require.EqualValues(t, 217, snapshot.VisibleRows)
	groups := identicalGroups(t, snapshot)
	counts := make([]int64, 0, len(groups))
	for _, group := range groups {
		counts = append(counts, group.Count)
	}
	require.ElementsMatch(t, []int64{201, 3, 4, 2, 2, 2}, counts)

	// Jump across unloaded pages and switch hidden projections without losing complete group counts.
	for _, includeHidden := range []bool{false, true} {
		for _, offset := range []int64{0, 200, 100} {
			rows, total, err := snapshot.SortedRows(offset, 100, includeHidden, entity.IdenticalSortKey_IDENTICAL_SORT_KEY_FILE_ID, entity.IdenticalSortOrder_IDENTICAL_SORT_ORDER_UNSPECIFIED)
			require.NoError(t, err)
			require.NotEmpty(t, rows)
			require.Equal(t, offset, rows[0].Position)
			require.Greater(t, total, offset)
			for _, row := range rows {
				if row.Group.Count != 201 {
					continue
				}
				if includeHidden {
					require.EqualValues(t, 201, row.DisplayCount)
				} else {
					require.EqualValues(t, 198, row.DisplayCount)
				}
			}
		}
	}
}

func requireReviewDuplicates(t *testing.T, lib *library.Library, appSettings *settingspkg.Module, documentsID, unavailableID int64) {
	// Count complete content groups across ordinary small search pages, not within one page.
	t.Helper()
	ctx := context.Background()
	groups := make(map[string]int)
	ids := make(map[int64]struct{})
	cursor := ""
	for {
		page, err := lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, "tag:duplicate-review AND has:duplicates", cursor, 2)
		require.NoError(t, err)
		for _, result := range page.Files {
			require.NotContains(t, ids, result.ID)
			ids[result.ID] = struct{}{}
			file, err := lib.GetFile(ctx, result.ID)
			require.NoError(t, err)
			require.NotEmpty(t, file.Signature)
			groups[string(file.Signature)]++
		}
		require.LessOrEqual(t, len(ids), 9)
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	sizes := make([]int, 0, len(groups))
	for _, count := range groups {
		sizes = append(sizes, count)
	}
	require.ElementsMatch(t, []int{2, 3, 4}, sizes)

	// All members are discoverable by tag; a Location filter does not erase matches elsewhere.
	page, err := lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, "tag:duplicate-review AND has:duplicates", "", 100)
	require.NoError(t, err)
	require.Len(t, page.Files, 9)
	page, err = lib.ListFileRows(ctx, 0, entity.FileScope_FILE_SCOPE_ALL, true, "location:"+strconv.FormatInt(documentsID, 10)+" AND has:duplicates", "", 100)
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	require.Equal(t, "original-only.txt", page.Files[0].Name)
	unversionedID := page.Files[0].ID

	// Global duplicates and an explicit Inspector selection remain actionable in saved-only Library views.
	settings, err := appSettings.Library.Current(ctx)
	require.NoError(t, err)
	_, err = appSettings.Library.Save(ctx, &entity.LibrarySettings{IncludeFilesWithoutVersions: false})
	require.NoError(t, err)
	selection, err := lib.InspectSelection(ctx, &entity.SelectionInspection{Selections: []*entity.FileSelection{{
		Scope:  entity.FileScope_FILE_SCOPE_ALL,
		Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: unversionedID}},
	}}})
	require.NoError(t, err)
	require.EqualValues(t, 1, selection.FileCount)
	require.Zero(t, selection.MissingOriginalCount)

	// The identical engine exposes complete groups and every member of each rendered page.
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, library.IdenticalScope{Source: library.IdenticalLibrary})
	require.NoError(t, err)
	defer snapshot.Close()
	grouped := identicalGroups(t, snapshot)
	var counts []int64
	for _, group := range grouped {
		counts = append(counts, group.Count)
		var count int64
		cursor := ""
		for {
			members, err := snapshot.Members(group.ID, cursor, 100)
			require.NoError(t, err)
			count += int64(len(members.Members))
			cursor = members.NextCursor
			if cursor == "" {
				break
			}
		}
		require.Equal(t, group.Count, count)
	}
	require.Subset(t, counts, []int64{2, 3, 4})

	// A Locations scope collects recorded originals under its roots, including an unavailable one.
	scoped, err := lib.OpenIdenticalSnapshot(ctx, library.IdenticalScope{
		Source: library.IdenticalLocations,
		Roots:  []library.IdenticalRoot{{LocationID: documentsID}, {LocationID: unavailableID}},
	})
	require.NoError(t, err)
	defer scoped.Close()
	locationGroups := identicalGroups(t, scoped)
	pair := false
	for _, group := range locationGroups {
		members, err := scoped.Members(group.ID, "", 100)
		require.NoError(t, err)
		hasLive, hasUnavailable := false, false
		for _, member := range members.Members {
			if member.Original == nil {
				continue
			}
			switch member.Original.Path {
			case "original-only.txt":
				hasLive = true
			case "copy-of-original-only.txt":
				hasUnavailable = true
			}
		}
		if hasLive && hasUnavailable {
			require.Equal(t, int64(2), group.Count)
			pair = true
		}
	}
	require.True(t, pair, "the cross-Location pair remains one complete group")
	_, err = appSettings.Library.Save(ctx, &entity.LibrarySettings{
		IncludeFilesWithoutVersions: settings.IncludeFilesWithoutVersions,
	})
	require.NoError(t, err)
}

func requireReviewImageVersions(
	t *testing.T, lib *library.Library, previews *previewpkg.Manager, root string, fileID int64,
) {
	// The existing image retains one File and three separately recoverable versions with different thumbnails.
	t.Helper()
	versions, more, err := lib.ListFileVersions(context.Background(), fileID, 0, 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, versions, 3)
	colors := []color.RGBA{
		{R: 28, G: 72, B: 126, A: 255}, {R: 145, G: 65, B: 25, A: 255}, {R: 26, G: 112, B: 77, A: 255},
	}
	for index, version := range versions {
		manifest, err := previews.Manifest(version.Signature)
		require.NoError(t, err)
		require.Equal(t, version.Signature, manifest.FileSignature)
		asset, err := previews.Open(version.Signature, "thumbnail")
		require.NoError(t, err)
		data, err := io.ReadAll(asset)
		require.NoError(t, err)
		require.NoError(t, asset.Close())
		image, err := png.Decode(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, colors[index], color.RGBAModel.Convert(image.At(0, 0)))
		copies, _, err := lib.ListContentCopies(context.Background(), version.Signature, 0, 10)
		require.NoError(t, err)
		require.Len(t, copies, 1)
		content, err := os.ReadFile(filepath.Join(root, "disks", "ata-REVIEW_HDD_001", "data", filepath.FromSlash(copies[0].Path)))
		require.NoError(t, err)
		require.Equal(t, content, data, "thumbnail must show this version's content, not the latest image")
	}
}

func requireReviewVersionHistory(t *testing.T, lib *library.Library, root string, currentID, budgetID int64) {
	// Ordinary saved files have publication dates, while legacy inventory explicitly lacks them.
	t.Helper()
	ctx := context.Background()
	budgetVersions, _, err := lib.ListFileVersions(ctx, budgetID, 0, 10)
	require.NoError(t, err)
	require.Len(t, budgetVersions, 1)
	require.NotNil(t, budgetVersions[0].FirstArchivedAtNS)
	require.NotNil(t, budgetVersions[0].LastArchivedAtNS)
	legacy, err := lib.GetByPath(ctx, library.Root.ID, "Tape Archive/legacy/board-minutes-2024.txt")
	require.NoError(t, err)
	require.Contains(t, legacy.Note, "original archive date was not recorded")
	legacyVersions, _, err := lib.ListFileVersions(ctx, legacy.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, legacyVersions, 1)
	require.Nil(t, legacyVersions[0].FirstArchivedAtNS)
	require.Nil(t, legacyVersions[0].LastArchivedAtNS)

	// Every seeded revision is a different recoverable content set, not a duplicate copy of one version.
	versions, more, err := lib.ListFileVersions(ctx, currentID, 0, 10)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, versions, 3)
	contents := []string{
		"First observed revision.\n",
		"Second revision: include the team's review comments.\n",
		"Third revision: approved notes with the final checklist and follow-up actions.\n",
	}
	signatures := make(map[string]bool, len(versions))
	for index, version := range versions {
		require.NotNil(t, version.FirstArchivedAtNS)
		require.Positive(t, *version.FirstArchivedAtNS)
		require.Equal(t, version.FirstArchivedAtNS, version.LastArchivedAtNS)
		require.EqualValues(t, len(contents[index]), version.Size)
		require.False(t, signatures[string(version.Signature)])
		signatures[string(version.Signature)] = true
		copies, more, err := lib.ListContentCopies(ctx, version.Signature, 0, 10)
		require.NoError(t, err)
		require.False(t, more)
		require.Len(t, copies, 1)
		content, err := os.ReadFile(filepath.Join(root, "disks", "ata-REVIEW_HDD_001", "data", filepath.FromSlash(copies[0].Path)))
		require.NoError(t, err)
		require.Equal(t, contents[index], string(content))
	}
}

func TestValidateRootRejectsSymlinkEscape(t *testing.T) {
	// Resolve outside every temporary root even when the checkout is itself temporary.
	directory := t.TempDir()
	alias := filepath.Join(directory, "outside")
	require.NoError(t, os.Symlink(filepath.VolumeName(directory)+string(filepath.Separator), alias))

	// Validation follows the link without creating or removing its target.
	_, err := validateRoot(filepath.Join(alias, "yatm-demo-escape"))
	require.ErrorContains(t, err, "must be inside a temporary directory")
}

func TestValidateListenRequiresLoopback(t *testing.T) {
	// Accept local review addresses and reject externally reachable listeners.
	for _, value := range []string{"127.0.0.1:18080", "localhost:18080", "[::1]:18080"} {
		actual, err := validateListen(value)
		require.NoError(t, err)
		require.Equal(t, value, actual)
	}
	for _, value := range []string{"", "0.0.0.0:18080", "127.0.0.1:0", "127.0.0.1:not-a-port"} {
		_, err := validateListen(value)
		require.Error(t, err)
	}
}

func TestValidateVideoPathRequiresMP4File(t *testing.T) {
	// Accept a regular MP4 and reject missing, non-MP4, and directory inputs.
	video := filepath.Join(t.TempDir(), "sample.mp4")
	require.NoError(t, os.WriteFile(video, []byte("fixture"), 0o644))
	actual, err := validateVideoPath(video)
	require.NoError(t, err)
	canonical, err := filepath.EvalSymlinks(video)
	require.NoError(t, err)
	require.Equal(t, canonical, actual)

	for _, value := range []string{filepath.Join(t.TempDir(), "missing.mp4"), t.TempDir()} {
		_, err := validateVideoPath(value)
		require.Error(t, err)
	}
	text := filepath.Join(t.TempDir(), "sample.txt")
	require.NoError(t, os.WriteFile(text, []byte("fixture"), 0o644))
	_, err = validateVideoPath(text)
	require.ErrorContains(t, err, ".mp4")
}

func openJobDB(t *testing.T, root string, id int64) *gorm.DB {
	t.Helper()
	db, err := resource.OpenSQLite(filepath.Join(root, "work", "jobs", strconv.FormatInt(id, 10), "state.db"))
	require.NoError(t, err)
	return db
}

func openReviewJobDB(t *testing.T, catalog *gorm.DB, root string, kind entity.JobKind, states ...entity.JobStatus) *gorm.DB {
	t.Helper()
	// Inspect active Bundles in descending creation order and close each rejected candidate.
	var jobs []struct {
		ID   int64
		Kind entity.JobKind
	}
	require.NoError(t, catalog.Table("jobs").Where("deleted_at_ns = 0").Order("id DESC").Find(&jobs).Error)
	for _, job := range jobs {
		db := openJobDB(t, root, job.ID)
		record := new(executor.JobRecord)
		require.NoError(t, db.First(record, 1).Error)
		if job.Kind == kind && (len(states) == 0 || record.Status == states[0]) {
			return db
		}
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	}
	t.Fatalf("Demo has no %s Job", kind)
	return nil
}

func openReviewScanDB(t *testing.T, catalog *gorm.DB, root string, matches func(*entity.ScanJobSpec) bool, state entity.JobStatus) *gorm.DB {
	t.Helper()
	// Match only active Scan Bundles, releasing database handles for unrelated fixtures.
	var jobs []struct{ ID int64 }
	require.NoError(t, catalog.Table("jobs").
		Where("deleted_at_ns = 0 AND kind = ?", entity.JobKind_JOB_KIND_SCAN).Order("id DESC").Find(&jobs).Error)
	for _, job := range jobs {
		db := openJobDB(t, root, job.ID)
		var config scanjob.Config
		require.NoError(t, db.First(&config, 1).Error)
		var record executor.JobRecord
		require.NoError(t, db.First(&record, 1).Error)
		if record.Status == state && matches(config.Spec) {
			return db
		}
		sqlDB, err := db.DB()
		require.NoError(t, err)
		require.NoError(t, sqlDB.Close())
	}
	t.Fatal("Demo has no Scan with the requested policy and state")
	return nil
}

func requireTableCount(t *testing.T, db *gorm.DB, model any, want int64) {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(model).Count(&count).Error)
	require.Equal(t, want, count)
}

// identicalGroups lists every group of a full snapshot through its retained row headers.
func identicalGroups(t *testing.T, s *library.IdenticalSnapshot) []library.IdenticalGroup {
	t.Helper()
	var groups []library.IdenticalGroup
	for offset := int64(0); offset < s.AllRows; {
		rows, _, err := s.SortedRows(offset, 200, true, entity.IdenticalSortKey_IDENTICAL_SORT_KEY_FILE_ID, entity.IdenticalSortOrder_IDENTICAL_SORT_ORDER_UNSPECIFIED)
		require.NoError(t, err)
		require.NotEmpty(t, rows)
		for _, row := range rows {
			if row.FileID == 0 {
				groups = append(groups, row.Group)
			}
		}
		offset += int64(len(rows))
	}
	require.EqualValues(t, s.GroupCount, len(groups))
	return groups
}

// requireReviewTrash checks the retired directory a reviewer finds in the Library Trash: it keeps its
// Files, and one File keeps two saved versions, so a permanent Delete reports non-zero counts.
func requireReviewTrash(t *testing.T, lib *library.Library) {
	t.Helper()
	ctx := context.Background()
	rows, err := lib.ListFileRows(ctx, library.TrashFileID, entity.FileScope_FILE_SCOPE_ALL, true, "", "", 100)
	require.NoError(t, err)
	retired := false
	var fileIDs []int64
	for _, row := range rows.Files {
		retired = retired || row.Name == retiredDirectory
		if row.Kind == entity.FileKind_FILE_KIND_REGULAR {
			fileIDs = append(fileIDs, row.ID)
		}
	}
	require.True(t, retired)
	require.Len(t, fileIDs, 3)
	versions, err := lib.CountFileVersions(ctx, fileIDs)
	require.NoError(t, err)
	require.EqualValues(t, 4, versions)
}

// requireReviewDisc checks the Disc keeps a filesystem UUID identity and holds copies of Files that
// also have Volume copies.
func requireReviewDisc(t *testing.T, lib *library.Library) {
	t.Helper()
	ctx := context.Background()
	_, uuid := discdevice.BurnUUID(discBurnedAt)
	disc, err := lib.GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_DISC, uuid)
	require.NoError(t, err)
	require.Equal(t, "Review Disc 01", disc.Name)
	require.NotNil(t, disc.Profile.GetDisc())
	require.Regexp(t, `^\d{4}(-\d{2}){6}$`, disc.Identity)
	positions, err := lib.ListMediaFilePositions(ctx, disc.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positions, len(discFiles))

	// A File's copies list the Disc beside its Volume copy.
	budget, err := lib.GetByPath(ctx, library.Root.ID, "Projects/aurora/budget.csv")
	require.NoError(t, err)
	copies, _, err := lib.ListContentCopies(ctx, budget.Signature, 0, 10)
	require.NoError(t, err)
	kinds := map[entity.MediaKind]bool{}
	for _, copy := range copies {
		media, err := lib.GetMedia(ctx, copy.MediaID)
		require.NoError(t, err)
		kinds[media.Kind] = true
	}
	require.True(t, kinds[entity.MediaKind_MEDIA_KIND_DISC])
	require.True(t, kinds[entity.MediaKind_MEDIA_KIND_VOLUME])
}
