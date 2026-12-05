//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

// discFiles is the content of the fixture disc; paths are relative to the disc root.
func discFiles(bigSize int) map[string][]byte {
	big := make([]byte, bigSize)
	rand.New(rand.NewSource(7)).Read(big)
	return map[string][]byte{
		"docs/readme.txt":  []byte("disc readme\n"),
		"photos/one.txt":   []byte("first photo bytes"),
		"photos/two.txt":   []byte("second photo bytes, different"),
		"archive/big.bin":  big,
		"archive/tiny.bin": {0, 1, 2, 3},
	}
}

func writeDiscTree(t *testing.T, root string, files map[string][]byte) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, content, 0o644))
	}
}

// discFacts are what a disc_info script reports for a device.
type discFacts struct {
	Identity string `json:"identity"`
	Format   string `json:"format"`
	Label    string `json:"label"`
}

// readDiscFacts runs a disc_info script on the device as the server does.
func readDiscFacts(t *testing.T, ctx context.Context, script, device string) discFacts {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out.json")
	command := exec.CommandContext(ctx, script)
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "DEVICE=" + device, "OUT=" + out}
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	var facts discFacts
	require.NoError(t, json.Unmarshal(data, &facts))
	return facts
}

// importDisc creates the Disc Media for the disc's facts the way an operator would: by Library import.
func importDisc(t *testing.T, ctx context.Context, conn *cliConnection, root string, facts discFacts) *entity.Media {
	t.Helper()
	identity := facts.Identity
	media := &library.Media{ID: 1, Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: identity, Name: facts.Label, Profile: entity.NewDiscProfile(facts.Label), CreatedAtNS: time.Now().UnixNano()}
	// The format detector needs the record type as each line's first key, so the lines are written in order.
	record, err := json.Marshal(media)
	require.NoError(t, err)
	snapshot := fmt.Sprintf("{\"type\":\"header\",\"format\":\"yatm-library-backup\",\"version\":1,\"entities\":[\"media\"]}\n{\"type\":\"media\",\"data\":%s}\n{\"type\":\"end\"}\n", record)
	path := filepath.Join(root, "disc-snapshot.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(snapshot), 0o600))
	_, err = conn.run(ctx, "library", "import", "--input", path)
	require.NoError(t, err)
	listed := new(entity.ListMediaResponse)
	cliResult(t, ctx, conn, listed, "media", "list", "--kind", "disc")
	require.Len(t, listed.Media, 1)
	require.Equal(t, identity, listed.Media[0].Identity)
	return listed.Media[0]
}

// scanMedium reads the medium in the device through the CLI and returns the Scan's id once its result is READY.
func scanMedium(t *testing.T, ctx context.Context, conn *cliConnection, device string) int64 {
	t.Helper()
	job := new(entity.CreateScanJobResponse)
	cliResult(t, ctx, conn, job, "scan", "media", "--device", device)
	waitCLIJob(t, ctx, conn, job.Job.Id, true)
	return job.Job.Id
}

// applyScan applies a READY Media Scan's result with the given choice flags and waits for the Job to complete.
func applyScan(t *testing.T, ctx context.Context, conn *cliConnection, id int64, choices ...string) {
	t.Helper()
	cliResult(t, ctx, conn, new(entity.ApplyScanJobResponse), append([]string{"scan", "apply", decimal(id)}, choices...)...)
	waitCLIJob(t, ctx, conn, id, false)
}

func scanEntries(t *testing.T, ctx context.Context, conn *cliConnection, jobID int64) map[string]*entity.ScanEntry {
	t.Helper()
	page := new(entity.ListScanJobEntriesResponse)
	cliResult(t, ctx, conn, page, "scan", "results", decimal(jobID), "--limit", "100")
	require.False(t, page.HasMore)
	entries := make(map[string]*entity.ScanEntry)
	for _, entry := range page.Entries {
		entries[entry.Path] = entry
	}
	return entries
}

// requireDiscCopies checks the READY read of a Disc whose copies are all recorded and unchanged.
func requireDiscCopies(t *testing.T, ctx context.Context, conn *cliConnection, jobID int64, media *entity.Media, count int) {
	t.Helper()
	progress := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, progress, "job", "progress", decimal(jobID))
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, progress.MediaKind)
	require.Equal(t, media.Id, progress.MediaId)
	require.Equal(t, media.Identity, progress.MediaIdentity)
	require.EqualValues(t, count, progress.MatchedCount)
	require.EqualValues(t, count, progress.UnchangedCount)
	require.Zero(t, progress.AddedCount+progress.ChangedCount+progress.RemovedCount+progress.MovedCount)
	require.Zero(t, progress.DamagedCount+progress.MissingCount+progress.UnreadableCount)
	for name, entry := range scanEntries(t, ctx, conn, jobID) {
		require.Equal(t, entity.ScanChange_SCAN_CHANGE_UNCHANGED, entry.Change, name)
		require.Equal(t, entity.ScanFinding_SCAN_FINDING_MATCH, entry.Finding, name)
		// The read's content equals the recorded copy's.
		require.NotEmpty(t, entry.Signature, name)
		require.NotNil(t, entry.Before, name)
		require.Equal(t, entry.Signature, entry.Before.Signature, name)
	}
}

// acceptDiscReading runs the first read, a second read and Restore of the Disc through the CLI against one device.
func acceptDiscReading(t *testing.T, ctx context.Context, conn *cliConnection, root, device string, media *entity.Media, files map[string][]byte) {
	t.Helper()

	// The first read finds every file new to the Disc's record; applying publishes them as Positions.
	scanID := scanMedium(t, ctx, conn, device)
	inventory := scanEntries(t, ctx, conn, scanID)
	require.Len(t, inventory, len(files))
	for name, content := range files {
		entry := inventory[name]
		require.NotNil(t, entry, name)
		require.EqualValues(t, len(content), entry.SizeBytes, name)
		require.Equal(t, entity.ScanChange_SCAN_CHANGE_ADDED, entry.Change, name)
	}
	first := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, first, "job", "progress", decimal(scanID))
	require.Equal(t, media.Id, first.MediaId)
	require.EqualValues(t, len(files), first.AddedCount)
	listed := new(entity.ListMediaPositionsResponse)
	cliResult(t, ctx, conn, listed, "media", "positions", decimal(media.Id))
	require.Empty(t, listed.Positions, "nothing reaches the Library before the apply")
	applyScan(t, ctx, conn, scanID)

	// A second read reads every file again and reports the copies healthy once applied.
	verifyID := scanMedium(t, ctx, conn, device)
	requireDiscCopies(t, ctx, conn, verifyID, media, len(files))
	applyScan(t, ctx, conn, verifyID)
	for name, entry := range scanEntries(t, ctx, conn, verifyID) {
		copies := new(entity.ListContentCopiesResponse)
		cliResult(t, ctx, conn, copies, "files", "copies", "--signature", hex.EncodeToString(entry.Signature))
		require.Len(t, copies.Positions, 1, name)
		require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, copies.Positions[0].Health, name)
	}

	// Restore needs saved Files: admit the inventory, then restore everything to a registered Location.
	imported := new(entity.ImportPositionsResponse)
	cliResult(t, ctx, conn, imported, "files", "import-positions", "--media-id", decimal(media.Id))
	require.EqualValues(t, len(files), imported.FileCount)
	destination := new(entity.CreateLocationResponse)
	cliResult(t, ctx, conn, destination, "location", "create", "--name", "Recovery", "--root", filepath.Join(root, "restore"))
	restored := new(entity.CreateRestoreJobResponse)
	cliResult(t, ctx, conn, restored, "restore", "create", "--file-id", "0", "--target-location", decimal(destination.Location.Id), "--directory", "out")
	waitCLIJob(t, ctx, conn, restored.Job.Id, true)
	cliResult(t, ctx, conn, new(entity.RestoreMediaResponse), "restore", "run", "disc", decimal(restored.Job.Id), "--device", device)
	waitCLIJob(t, ctx, conn, restored.Job.Id, false)
	found := 0
	require.NoError(t, filepath.WalkDir(filepath.Join(root, "restore", "out"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		relative, err := filepath.Rel(filepath.Join(root, "restore", "out"), path)
		require.NoError(t, err)
		for name, content := range files {
			if strings.HasSuffix(filepath.ToSlash(relative), "/"+name) {
				actual, err := os.ReadFile(path)
				require.NoError(t, err)
				require.True(t, bytes.Equal(content, actual), "restored bytes differ: %s", name)
				found++
			}
		}
		return nil
	}))
	require.Equal(t, len(files), found)
}

func TestDiscReadingWithStubScripts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	files := discFiles(64 << 10)
	tree := filepath.Join(work, "tree")
	writeDiscTree(t, tree, files)

	// The device is an image whose facts the reader parses; the stub scripts stand in for mounting it.
	// The server's disc_info is a stand-in that reports each image's facts.
	discInfo := disctest.DiscInfo(t)
	image := disctest.WriteDisc(t, "2024-03-04-05-06-07-08", "PHOTOS")
	other := disctest.WriteDisc(t, "2024-03-04-05-06-07-09", "OTHER")
	log := filepath.Join(work, "scripts.log")
	mount := filepath.Join(work, "disc_mount")
	umount := filepath.Join(work, "disc_umount")
	require.NoError(t, os.WriteFile(mount, []byte(fmt.Sprintf("#!/bin/sh\nset -eu\nPATH=/usr/bin:/bin\necho mount >> %q\ncp -Rp %q/. \"$MOUNT_POINT\"/\n", log, tree)), 0o755))
	require.NoError(t, os.WriteFile(umount, []byte(fmt.Sprintf("#!/bin/sh\nset -eu\nPATH=/usr/bin:/bin\necho umount >> %q\nrm -rf \"$MOUNT_POINT\"/*\n", log)), 0o755))
	ran := func() string { data, _ := os.ReadFile(log); return string(data) }

	// Disc devices are absolute paths; a symlink keeps the configured spelling while the loaded disc is swapped.
	device := filepath.Join(work, "drive")
	require.NoError(t, os.Symlink(image, device))
	conn, root := startBinaryInstallationWith(t, func(conf *config.Config) {
		conf.DiscDevices = []string{device}
		conf.Scripts.Disc = config.DiscScripts{Info: discInfo, Mount: mount, Umount: umount}
	})

	devices := new(entity.ListDevicesResponse)
	cliResult(t, ctx, conn, devices, "device", "list")
	require.Len(t, devices.Devices, 1)
	require.Equal(t, device, devices.Devices[0].Device)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_DISC, devices.Devices[0].Kind)
	require.False(t, devices.Devices[0].Busy)

	media := importDisc(t, ctx, conn, root, readDiscFacts(t, ctx, discInfo, image))

	inspected := new(entity.InspectMediaResponse)
	cliResult(t, ctx, conn, inspected, "media", "inspect", "disc", "--device", device)
	require.Equal(t, media.Identity, inspected.Identity)
	require.Equal(t, media.Id, inspected.GetMedia().GetId())
	require.Equal(t, "PHOTOS", inspected.GetProfile().GetLabel())
	require.Empty(t, ran(), "inspection never mounts")

	acceptDiscReading(t, ctx, conn, root, device, media, files)
	require.Equal(t, "mount\numount\nmount\numount\nmount\numount\n", ran())

	// A disc without a Library record is read like any other; applying adds it as a new Disc named after its identity.
	require.NoError(t, os.Remove(device))
	require.NoError(t, os.Symlink(other, device))
	otherID := scanMedium(t, ctx, conn, device)
	progress := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, progress, "job", "progress", decimal(otherID))
	require.Equal(t, entity.MediaKind_MEDIA_KIND_DISC, progress.MediaKind)
	require.Zero(t, progress.MediaId, "the disc has no Library record yet")
	require.Equal(t, "2024-03-04-05-06-07-09", progress.MediaIdentity)
	require.EqualValues(t, len(files), progress.AddedCount)
	// A medium without a record offers no choice.
	_, err = conn.run(ctx, "scan", "apply", decimal(otherID), "--changed", "take")
	require.Error(t, err)
	applyScan(t, ctx, conn, otherID)
	added := new(entity.ListMediaResponse)
	cliResult(t, ctx, conn, added, "media", "list", "--kind", "disc")
	require.Len(t, added.Media, 2)
	for _, candidate := range added.Media {
		if candidate.Id == media.Id {
			continue
		}
		require.Equal(t, "2024-03-04-05-06-07-09", candidate.Identity)
		require.Equal(t, candidate.Identity, candidate.Name)
	}

	// A disc is identified by its UUID alone: one whose label differs from its record is still that record's disc.
	relabeled := disctest.WriteDisc(t, "2024-03-04-05-06-07-08", "RELABELED")
	require.NoError(t, os.Remove(device))
	require.NoError(t, os.Symlink(relabeled, device))
	relabeledID := scanMedium(t, ctx, conn, device)
	cliResult(t, ctx, conn, progress, "job", "progress", decimal(relabeledID))
	require.Equal(t, media.Id, progress.MediaId)
}

func TestDiscReadingFromLoopDevice(t *testing.T) {
	if os.Getenv("YATM_E2E_DISC_LOOP") != "1" {
		t.Skip("set YATM_E2E_DISC_LOOP=1 as root on Linux to run the loop-device Disc test")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("the loop-device Disc test needs Linux and root")
	}
	for _, tool := range []string{"genisoimage", "blkid", "losetup", "dmsetup", "blockdev", "findmnt", "mount", "umount"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sh := func(name string, args ...string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		require.NoError(t, err, "%s %v: %s", name, args, output)
		return strings.TrimSpace(string(output))
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	// A real ISO 9660 image with Rock Ridge and Joliet names and one large file.
	const bigSize = 8 << 20
	files := discFiles(bigSize)
	tree := filepath.Join(work, "tree")
	writeDiscTree(t, tree, files)
	image := filepath.Join(work, "disc.iso")
	sh("genisoimage", "-quiet", "-R", "-J", "-V", "E2EDISC", "-o", image, tree)

	// Attach it read-only; every device and mount is removed even when an assertion fails.
	loop := sh("losetup", "-r", "--find", "--show", image)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", loop).Run() })
	// A device-mapper table holds its underlying device exclusively, so it gets a loop device of its own.
	underlying := sh("losetup", "-r", "--find", "--show", image)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", underlying).Run() })

	// Locate the large file's data by its first sector and put one unreadable sector inside it.
	raw, err := os.ReadFile(image)
	require.NoError(t, err)
	start := bytes.Index(raw, files["archive/big.bin"][:2048])
	require.Positive(t, start)
	require.Zero(t, start%2048, "file data starts on a sector boundary")
	badSector := int64(start/512) + 100*4 // 100 ISO sectors into the file, in 512-byte units
	require.Equal(t, 1, bytes.Count(raw, files["archive/big.bin"][:2048]))
	total, err := strconv.ParseInt(sh("blockdev", "--getsz", underlying), 10, 64)
	require.NoError(t, err)
	name := fmt.Sprintf("yatm-disc-e2e-%d", os.Getpid())
	table := fmt.Sprintf("0 %d linear %s 0\n%d 4 error\n%d %d linear %s %d\n", badSector, underlying, badSector, badSector+4, total-badSector-4, underlying, badSector+4)
	command := exec.CommandContext(ctx, "dmsetup", "create", name)
	command.Stdin = strings.NewReader(table)
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	t.Cleanup(func() { _ = exec.Command("dmsetup", "remove", "--retry", name).Run() })
	damaged := "/dev/mapper/" + name

	// The bundled scripts are copied unchanged and configured like an operator's installation; both the
	// loop device and the /dev/mapper path go through them.
	scripts := map[string]string{}
	for _, script := range []string{"disc_info", "disc_mount", "disc_umount"} {
		content, err := os.ReadFile(filepath.Join("..", "scripts", "disc", strings.TrimPrefix(script, "disc_")))
		require.NoError(t, err)
		scripts[script] = filepath.Join(work, script)
		require.NoError(t, os.WriteFile(scripts[script], content, 0o755))
	}
	conn, root := startBinaryInstallationWith(t, func(conf *config.Config) {
		conf.DiscDevices = []string{loop, damaged}
		conf.Scripts.Disc = config.DiscScripts{Info: scripts["disc_info"], Mount: scripts["disc_mount"], Umount: scripts["disc_umount"]}
	})
	facts := readDiscFacts(t, ctx, scripts["disc_info"], loop)
	require.Equal(t, "iso9660", facts.Format)
	media := importDisc(t, ctx, conn, root, facts)
	acceptDiscReading(t, ctx, conn, root, loop, media, files)

	// The same facts on a device with one unreadable sector: that file is unreadable, the others healthy.
	verifyID := scanMedium(t, ctx, conn, damaged)
	entries := scanEntries(t, ctx, conn, verifyID)
	require.Len(t, entries, len(files))
	for name, entry := range entries {
		want := entity.ScanFinding_SCAN_FINDING_MATCH
		if name == "archive/big.bin" {
			want = entity.ScanFinding_SCAN_FINDING_UNREADABLE
		}
		require.Equal(t, want, entry.Finding, "%s: %s", name, entry.Detail)
	}
	progress := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, progress, "job", "progress", decimal(verifyID))
	require.EqualValues(t, len(files)-1, progress.MatchedCount)
	require.EqualValues(t, 1, progress.UnreadableCount)
}
