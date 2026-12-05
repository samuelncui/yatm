package scan

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const discIdentity = "2024-03-04-05-06-07-08"

// setupDiscScan registers the Disc of an image file used as the configured device. The stub mount script
// copies a fixture tree into MOUNT_POINT and the unmount script removes it. The Library records the Disc
// with the given label, or has no record of it when recordedLabel is empty.
func setupDiscScan(t *testing.T, recordedLabel string) (*executor.Executor, *library.Media, string) {
	t.Helper()
	return setupDiscScanCopying(t, recordedLabel, nil)
}

// setupDiscScanCopying also has the mount script copy each fixture file, given by its path on the
// host under its path on the Disc.
func setupDiscScanCopying(t *testing.T, recordedLabel string, fixtures map[string]string) (*executor.Executor, *library.Media, string) {
	t.Helper()
	root := t.TempDir()
	db, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, libraryDB)
	lib := library.NewWithSettings(libraryDB, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())

	// Sessions create their mount point in the temporary directory; keep it inside the test's own.
	t.Setenv("TMPDIR", t.TempDir())
	device := disctest.WriteDisc(t, discIdentity, "PHOTOS")
	var media *library.Media
	if recordedLabel != "" {
		media, err = lib.CreateMedia(context.Background(), &library.Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: discIdentity, Name: "photos", Profile: entity.NewDiscProfile(recordedLabel)})
		require.NoError(t, err)
	}

	mount := filepath.Join(root, "disc_mount")
	script := "#!/bin/sh\nset -eu\nmkdir -p \"$MOUNT_POINT/sub\"\nprintf one > \"$MOUNT_POINT/a.txt\"\nprintf two > \"$MOUNT_POINT/sub/b.txt\"\n"
	for onDisc, onHost := range fixtures {
		script += fmt.Sprintf("cp '%s' \"$MOUNT_POINT/%s\"\n", onHost, onDisc)
	}
	require.NoError(t, os.WriteFile(mount, []byte(script), 0o755))
	umount := filepath.Join(root, "disc_umount")
	require.NoError(t, os.WriteFile(umount, []byte("#!/bin/sh\nset -eu\nrm -rf \"$MOUNT_POINT\"/*\n"), 0o755))
	exe := executor.NewWithCatalog(db, db, lib, settings, nil, []string{device}, executor.Paths{Work: filepath.Join(root, "work")},
		executor.Scripts{Discs: devicepkg.DiscScripts{Info: disctest.DiscInfo(t), Mount: mount, Umount: umount}}, nil)
	require.NoError(t, exe.AutoMigrate())
	return exe, media, device
}

// createDiscScan starts a Media Scan of the Disc in the device.
func createDiscScan(t *testing.T, exe *executor.Executor, device string) int64 {
	t.Helper()
	reply, err := (&service{exe: exe}).Create(context.Background(), &entity.CreateScanJobRequest{
		Spec: &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}},
	})
	require.NoError(t, err)
	return reply.Job.Id
}

func discPositionPaths(t *testing.T, exe *executor.Executor, mediaID int64) []string {
	t.Helper()
	positions, err := exe.Lib().ListMediaFilePositions(context.Background(), mediaID, "", 10)
	require.NoError(t, err)
	paths := make([]string, 0, len(positions))
	for _, position := range positions {
		paths = append(paths, position.Path)
	}
	return paths
}

func TestDiscScanReadsItsDeviceAndAppliesTheResult(t *testing.T) {
	ctx := context.Background()
	exe, media, device := setupDiscScan(t, "PHOTOS")

	// A Disc Scan reads the mounted tree and waits for its result to be applied.
	id := createDiscScan(t, exe, device)
	ready := waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	require.Empty(t, ready.Error)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, progress.MediaKind)
	require.Equal(t, media.ID, progress.MediaId)
	require.Equal(t, discIdentity, progress.MediaIdentity)
	require.EqualValues(t, 2, progress.AddedCount)
	require.Empty(t, discPositionPaths(t, exe, media.ID), "nothing reaches the Library before the result is applied")

	// A Disc cannot change in place, so applying takes no choice.
	_, err = (&service{exe: exe}).Apply(ctx, &entity.ApplyScanJobRequest{Id: id, Vanished: entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE})
	require.ErrorContains(t, err, "offers no vanished choice")
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	require.ElementsMatch(t, []string{"a.txt", "sub/b.txt"}, discPositionPaths(t, exe, media.ID))
}

// setupDiscScanSuggesting is setupDiscScan for an unrecorded Disc whose disc_info stand-in suggests name.
func setupDiscScanSuggesting(t *testing.T, name string) (*executor.Executor, string) {
	t.Helper()
	root := t.TempDir()
	db, err := resource.OpenSQLite(filepath.Join(root, "executor.db"))
	require.NoError(t, err)
	libraryDB, err := resource.OpenSQLite(filepath.Join(root, "library.db"))
	require.NoError(t, err)
	settings := testSettings(t, libraryDB)
	lib := library.NewWithSettings(libraryDB, settings.LibraryReader)
	require.NoError(t, lib.AutoMigrate())
	require.NoError(t, settings.AutoMigrate())

	t.Setenv("TMPDIR", t.TempDir())
	device := disctest.WriteDiscSuggesting(t, discIdentity, "PHOTOS", name)
	mount := filepath.Join(root, "disc_mount")
	require.NoError(t, os.WriteFile(mount, []byte("#!/bin/sh\nset -eu\nmkdir -p \"$MOUNT_POINT/sub\"\nprintf one > \"$MOUNT_POINT/a.txt\"\nprintf two > \"$MOUNT_POINT/sub/b.txt\"\n"), 0o755))
	umount := filepath.Join(root, "disc_umount")
	require.NoError(t, os.WriteFile(umount, []byte("#!/bin/sh\nset -eu\nrm -rf \"$MOUNT_POINT\"/*\n"), 0o755))
	exe := executor.NewWithCatalog(db, db, lib, settings, nil, []string{device}, executor.Paths{Work: filepath.Join(root, "work")},
		executor.Scripts{Discs: devicepkg.DiscScripts{Info: disctest.DiscInfo(t), Mount: mount, Umount: umount}}, nil)
	require.NoError(t, exe.AutoMigrate())
	return exe, device
}

func TestDiscScanNamesANewRecordAfterTheSuggestedNameOrTheIdentity(t *testing.T) {
	// The record a Scan creates takes the name disc_info suggested, else the identity.
	ctx := context.Background()
	for _, test := range []struct {
		name      string
		suggested string
		wantName  func(identity string) string
	}{
		{name: "a suggested name", suggested: "Family Photos 2024", wantName: func(string) string { return "Family Photos 2024" }},
		{name: "a suggested name that is no valid label", suggested: strings.Repeat("x", 33), wantName: func(identity string) string { return identity }},
		{name: "no suggested name", wantName: func(identity string) string { return identity }},
	} {
		t.Run(test.name, func(t *testing.T) {
			exe, device := setupDiscScanSuggesting(t, test.suggested)
			id := createDiscScan(t, exe, device)
			waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
			applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
			require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
			stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_DISC, discIdentity)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, test.wantName(discIdentity), stored.Name)
		})
	}
}

func TestDiscScanAddsADiscWithoutALibraryRecord(t *testing.T) {
	ctx := context.Background()
	exe, _, device := setupDiscScan(t, "")
	id := createDiscScan(t, exe, device)
	waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_DISC, discIdentity)
	require.NoError(t, err)
	require.Nil(t, stored, "reading creates no record")

	// Applying creates the record from the identified disc with every readable file.
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	stored, err = exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_DISC, discIdentity)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, "PHOTOS", stored.Profile.GetLabel())
	require.ElementsMatch(t, []string{"a.txt", "sub/b.txt"}, discPositionPaths(t, exe, stored.ID))
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, stored.ID, progress.MediaId)
}

func TestDiscScanIdentifiesADiscByItsUUIDAlone(t *testing.T) {
	// A disc whose label differs from the record of its UUID is that record's disc; the record keeps
	// its own profile.
	ctx := context.Background()
	exe, media, device := setupDiscScan(t, "ARCHIVE")
	id := createDiscScan(t, exe, device)
	waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	progress, err := (&service{exe: exe}).GetProgress(ctx, &entity.GetScanJobProgressRequest{Id: id})
	require.NoError(t, err)
	require.Equal(t, media.ID, progress.MediaId)
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	require.ElementsMatch(t, []string{"a.txt", "sub/b.txt"}, discPositionPaths(t, exe, media.ID))
	stored, err := exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_DISC, discIdentity)
	require.NoError(t, err)
	require.Equal(t, "ARCHIVE", stored.Profile.GetLabel())
}

func TestDiscScanMarksChangedAndVanishedCopiesWithoutAChoice(t *testing.T) {
	// A Disc keeps what it holds: a copy whose content differs is damaged and a copy it no longer
	// shows is missing, and both records stay.
	ctx := context.Background()
	exe, media, device := setupDiscScan(t, "PHOTOS")
	modified := time.Unix(10, 0)
	before, gone := sha256.Sum256([]byte("zzz")), sha256.Sum256([]byte("gone"))
	commitScanPositions(t, exe, media,
		&library.MediaFile{Path: "a.txt", Size: 3, Mode: 0o644, ModTime: modified, Hash: before[:]},
		&library.MediaFile{Path: "gone.txt", Size: 4, Mode: 0o644, ModTime: modified, Hash: gone[:]})
	positionsBefore, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	require.Len(t, positionsBefore, 2)

	id := createDiscScan(t, exe, device)
	waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	positions, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	health := map[string]entity.PositionHealth{}
	for _, position := range positions {
		health[position.Path] = position.HealthStatus
	}
	require.Equal(t, map[string]entity.PositionHealth{"a.txt": entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		"gone.txt": entity.PositionHealth_POSITION_HEALTH_MISSING, "sub/b.txt": entity.PositionHealth_POSITION_HEALTH_HEALTHY}, health)
	require.Equal(t, positionsBefore[0].Signature, positions[0].Signature, "damage keeps the recorded content")
}

func TestDiscScanComparesCompressedCopiesWithTheirStoredSignature(t *testing.T) {
	// A Disc has no markers, so every compressed copy is read as is and compared with the recorded
	// stored signature. The Disc keeps what it holds: the copy whose bytes differ is damaged, with its
	// record's content kept, and the intact copy stays healthy.
	ctx := context.Background()
	fixtures := t.TempDir()
	recorded := map[string]*library.MediaFile{}
	files := map[string]string{}
	for _, name := range []string{"intact.txt.yatm.zst", "damaged.txt.yatm.zst"} {
		plain := compressedPlain(name)
		host := filepath.Join(fixtures, name)
		stored := writeCompressedCopy(t, host, plain, compression.Zstd)
		require.NoError(t, os.Chtimes(host, time.Unix(10, 0), time.Unix(10, 0)))
		hash := sha256.Sum256(plain)
		recorded[name] = &library.MediaFile{Path: name, Size: int64(len(plain)), StoredSize: proto.Int64(stored), Mode: 0o644, ModTime: time.Unix(10, 0),
			Hash: hash[:], StorageMetadata: &entity.StorageMetadata{Compression: "zstd", StoredSignature: storedSignatureOf(t, host)}}
		files[name] = host
		// A disc filesystem keeps no marker, whether or not the copy tool carries it over.
		damageMarker(t, host)
	}
	// The Disc's copy of the damaged one differs in a byte behind the same size.
	content, err := os.ReadFile(files["damaged.txt.yatm.zst"])
	require.NoError(t, err)
	content[len(content)/2] ^= 0xff
	require.NoError(t, os.WriteFile(files["damaged.txt.yatm.zst"], content, 0o644))

	exe, media, device := setupDiscScanCopying(t, "PHOTOS", files)
	commitScanPositions(t, exe, media, recorded["damaged.txt.yatm.zst"], recorded["intact.txt.yatm.zst"])
	before, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)

	id := createDiscScan(t, exe, device)
	waitScanStatus(t, exe, id, entity.JobStatus_JOB_STATUS_READY)
	applied := applyScanJob(t, exe, id, &entity.ApplyScanJobRequest{})
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, applied.Status, applied.Error)
	after, err := exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	health := map[string]entity.PositionHealth{}
	for _, position := range after {
		health[position.Path] = position.HealthStatus
	}
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, health["intact.txt.yatm.zst"])
	require.Equal(t, entity.PositionHealth_POSITION_HEALTH_DAMAGED, health["damaged.txt.yatm.zst"])
	for _, position := range after {
		for _, was := range before {
			if was.Path != position.Path {
				continue
			}
			require.Equal(t, was.Signature, position.Signature, position.Path)
			require.Equal(t, was.StoredSize, position.StoredSize, position.Path)
			require.True(t, proto.Equal(was.StorageMetadata, position.StorageMetadata), position.Path)
		}
	}
}
