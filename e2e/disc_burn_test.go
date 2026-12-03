//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/config"
	"github.com/stretchr/testify/require"
)

// discBurnStubs are stand-ins for disc_info, disc_burn, disc_mount and disc_umount. A loaded disc
// is an image file behind the configured device symlink; an absent or empty image is blank. The
// burn reads every file its list names, writes the facts the disc_info stand-in reports and keeps the
// burned tree beside the loaded image, which the mount stub copies back.
const discBurnStubs = `#!/bin/sh
set -eu
PATH=/usr/bin:/bin
work=%q
echo "$(basename "$0")" >> "$work/scripts.log"
case "$(basename "$0")" in
disc_info)
	if [ -s "$DEVICE" ]; then
		type= uuid= label=
		while IFS='=' read -r key value; do
			case "$key" in TYPE) type=$value ;; UUID) uuid=$value ;; LABEL) label=$value ;; esac
		done < "$DEVICE"
		printf '{"identity": "%%s", "format": "%%s", "label": "%%s", "blank": false}\n' "$uuid" "$type" "$label" > "$OUT"
	else
		printf '{"identity": "", "blank": true, "capacity_bytes": %%s}\n' "$(cat "$work/capacity")" > "$OUT"
	fi
	;;
disc_burn)
	[ ! -s "$DEVICE" ]
	[ ! -e "$work/fail-burn" ]
	uuid=$(printf '%%s' "$VOLUME_UUID" | sed 's/^\(....\)\(..\)\(..\)\(..\)\(..\)\(..\)\(..\)$/\1-\2-\3-\4-\5-\6-\7/')
	printf 'TYPE=iso9660\nUUID=%%s\nLABEL=%%s\n' "$uuid" "$VOLUME_ID" > "$DEVICE"
	tree="$(readlink -f "$DEVICE").tree"
	rm -rf "$tree"
	mkdir "$tree"
	tab=$(printf '\t')
	while IFS="$tab" read -r disc source; do
		mkdir -p "$tree/$(dirname "$disc")"
		cp -p "$source" "$tree/$disc"
	done < "$FILE_LIST"
	if [ -e "$work/corrupt" ]; then
		printf x | dd of="$(find "$tree" -type f | sort | head -n 1)" bs=1 count=1 conv=notrunc 2>/dev/null
	fi
	;;
disc_mount)
	cp -Rp "$(readlink -f "$DEVICE").tree"/. "$MOUNT_POINT"/
	;;
disc_umount)
	rm -rf "$MOUNT_POINT"/*
	;;
esac
`

func TestDiscBurningWithStubScripts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	work, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	scripts := map[string]string{}
	for _, name := range []string{"disc_info", "disc_burn", "disc_mount", "disc_umount"} {
		scripts[name] = filepath.Join(work, name)
		require.NoError(t, os.WriteFile(scripts[name], []byte(fmt.Sprintf(discBurnStubs, work)), 0o755))
	}
	ran := func() string {
		data, _ := os.ReadFile(filepath.Join(work, "scripts.log"))
		require.NoError(t, os.RemoveAll(filepath.Join(work, "scripts.log")))
		return string(data)
	}
	device := filepath.Join(work, "drive")
	load := func(image string) {
		_ = os.Remove(device)
		require.NoError(t, os.Symlink(filepath.Join(work, image), device))
	}
	// Two files fit the first disc after the fixed overhead; the third needs a second disc.
	require.NoError(t, os.WriteFile(filepath.Join(work, "capacity"), []byte(fmt.Sprint(4<<20+1536<<10)), 0o644))

	conn, root := startBinaryInstallationWith(t, func(conf *config.Config) {
		conf.DiscDevices = []string{device}
		conf.Scripts.DiscInfo, conf.Scripts.DiscBurn = scripts["disc_info"], scripts["disc_burn"]
		conf.Scripts.DiscMount, conf.Scripts.DiscUmount = scripts["disc_mount"], scripts["disc_umount"]
	})
	contents := map[string][]byte{}
	for _, name := range []string{"one.bin", "two.bin", "three.bin"} {
		contents[name] = bytes.Repeat([]byte(name[:1]), 600<<10)
		require.NoError(t, os.WriteFile(filepath.Join(root, "originals", name), contents[name], 0o644))
	}
	location := new(entity.CreateLocationResponse)
	cliResult(t, ctx, conn, location, "location", "create", "--name", "Originals", "--root", filepath.Join(root, "originals"))
	analyzed := new(entity.CreateScanJobResponse)
	cliResult(t, ctx, conn, analyzed, "analyze", "create", decimal(location.Location.Id))
	waitCLIJob(t, ctx, conn, analyzed.Job.Id, false)
	archive := new(entity.CreateArchiveJobResponse)
	cliResult(t, ctx, conn, archive, "archive", "create", "--location", decimal(location.Location.Id)+":")
	waitCLIJob(t, ctx, conn, archive.Job.Id, true)
	write := func(name string) {
		_, _ = conn.run(ctx, "archive", "write", "disc", decimal(archive.Job.Id), "--device", device, "--name", name)
	}
	discs := func() []*entity.Media {
		listed := new(entity.ListMediaResponse)
		cliResult(t, ctx, conn, listed, "media", "list", "--kind", "disc")
		return listed.Media
	}

	// A disc that is not blank stops before anything is staged or burned.
	require.NoError(t, os.WriteFile(filepath.Join(work, "used.img"), []byte("written"), 0o644))
	load("used.img")
	write("Used")
	waitCLIJob(t, ctx, conn, archive.Job.Id, true)
	require.Equal(t, "disc_info\n", ran())
	require.Empty(t, discs())

	// A failed burn creates no Disc and leaves every file pending for another blank disc.
	load("first.img")
	require.NoError(t, os.WriteFile(filepath.Join(work, "fail-burn"), nil, 0o644))
	write("First")
	waitCLIJob(t, ctx, conn, archive.Job.Id, true)
	require.Equal(t, "disc_info\ndisc_burn\n", ran())
	require.Empty(t, discs())
	require.NoError(t, os.Remove(filepath.Join(work, "fail-burn")))

	// The first disc takes what fits, and the read-back returns its one damaged file to pending; the
	// Job then waits for the next blank disc, which takes the rest.
	require.NoError(t, os.WriteFile(filepath.Join(work, "corrupt"), nil, 0o644))
	write("First")
	waitCLIJob(t, ctx, conn, archive.Job.Id, true)
	require.Equal(t, "disc_info\ndisc_burn\ndisc_info\ndisc_mount\ndisc_umount\n", ran())
	require.NoError(t, os.Remove(filepath.Join(work, "corrupt")))
	load("second.img")
	write("Second")
	waitCLIJob(t, ctx, conn, archive.Job.Id, false)
	require.Equal(t, "disc_info\ndisc_burn\ndisc_info\ndisc_mount\ndisc_umount\n", ran())

	// Each Disc's identity comes from the facts its burned disc reports, and its name is its label.
	burned := discs()
	require.Len(t, burned, 2)
	counts := map[string]int{}
	for _, media := range burned {
		image := map[string]string{"First": "first.img", "Second": "second.img"}[media.Name]
		facts := readDiscFacts(t, ctx, scripts["disc_info"], filepath.Join(work, image))
		require.Equal(t, media.Name, facts.Label)
		require.Equal(t, facts.Identity, media.Identity)
		require.Regexp(t, `^\d{4}(-\d{2}){6}$`, facts.Identity)
		require.Equal(t, entity.MediaAccess_MEDIA_ACCESS_SEQUENTIAL, media.Capabilities.Write)
	}
	names := map[int64]string{burned[0].Id: burned[0].Name, burned[1].Id: burned[1].Name}
	manifest := new(entity.ListArchiveJobFilesResponse)
	cliResult(t, ctx, conn, manifest, "archive", "files", decimal(archive.Job.Id), "--limit", "10")
	require.Len(t, manifest.Items, 3)
	for _, item := range manifest.Items {
		require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status, item.File.SourcePath)
		require.NotNil(t, item.MediaId, item.File.SourcePath)
		counts[names[item.GetMediaId()]]++

		// The read-back is the copy's first check.
		directory := strings.TrimPrefix(path.Dir(item.File.MediaPath)+"/", "./")
		positions := new(entity.ListMediaPositionsResponse)
		cliResult(t, ctx, conn, positions, "media", "positions", decimal(item.GetMediaId()), "--directory", directory)
		found := false
		for _, position := range positions.Positions {
			if position.Path == item.File.MediaPath {
				found = true
				require.Equal(t, entity.PositionHealth_POSITION_HEALTH_HEALTHY, position.Health, position.Path)
			}
		}
		require.True(t, found, item.File.MediaPath)
	}
	require.Equal(t, map[string]int{"First": 1, "Second": 2}, counts)

	// The burned copies read back through the Disc read path.
	for _, media := range burned {
		load(map[string]string{"First": "first.img", "Second": "second.img"}[media.Name])
		verify := scanMedium(t, ctx, conn, device)
		progress := new(entity.GetScanJobProgressResponse)
		cliResult(t, ctx, conn, progress, "job", "progress", decimal(verify))
		require.Equal(t, media.Id, progress.MediaId, media.Name)
		require.EqualValues(t, counts[media.Name], progress.MatchedCount, media.Name)
		require.Zero(t, progress.DamagedCount+progress.MissingCount+progress.UnreadableCount, media.Name)
		applyScan(t, ctx, conn, verify)
	}
}

func TestDiscBurningWithXorriso(t *testing.T) {
	for _, tool := range []string{"xorriso", "blkid"} {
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

	// The bundled scripts burn into an image file, which xorriso writes like a blank disc. With root,
	// a read-only loop device over the burned image, reached through the configured reader symlink,
	// reads the Disc back through the bundled mount scripts.
	image := filepath.Join(work, "disc.img")
	reader := filepath.Join(work, "reader")
	devices := []string{image, reader}
	withLoop := os.Getenv("YATM_E2E_DISC_LOOP") == "1" && runtime.GOOS == "linux" && os.Geteuid() == 0
	scripts := map[string]string{}
	for _, name := range []string{"disc_info", "disc_burn", "disc_mount", "disc_umount"} {
		content, err := os.ReadFile(filepath.Join("..", "scripts", name))
		require.NoError(t, err)
		scripts[name] = filepath.Join(work, name)
		require.NoError(t, os.WriteFile(scripts[name], content, 0o755))
	}
	conn, root := startBinaryInstallationWith(t, func(conf *config.Config) {
		conf.DiscDevices = devices
		conf.Scripts.DiscInfo, conf.Scripts.DiscBurn = scripts["disc_info"], scripts["disc_burn"]
		conf.Scripts.DiscMount, conf.Scripts.DiscUmount = scripts["disc_mount"], scripts["disc_umount"]
	})

	// Rock Ridge keeps names that plain ISO 9660 and Joliet cannot hold.
	files := discFiles(3 << 20)
	files["名前 with spaces/a very long file name that exceeds the sixty-four characters of Joliet.txt"] = []byte("long name")
	files["new\nline and \\ backslash \"quote\".txt"] = bytes.Repeat([]byte("a compressible burn "), 1024)
	writeDiscTree(t, filepath.Join(root, "originals"), files)
	location := new(entity.CreateLocationResponse)
	cliResult(t, ctx, conn, location, "location", "create", "--name", "Originals", "--root", filepath.Join(root, "originals"))
	analyzed := new(entity.CreateScanJobResponse)
	cliResult(t, ctx, conn, analyzed, "analyze", "create", decimal(location.Location.Id))
	waitCLIJob(t, ctx, conn, analyzed.Job.Id, false)
	archive := new(entity.CreateArchiveJobResponse)
	cliResult(t, ctx, conn, archive, "archive", "create", "--location", decimal(location.Location.Id)+":")
	waitCLIJob(t, ctx, conn, archive.Job.Id, true)
	// The bundled mount script takes a block device, so this burn into an image file skips read-back.
	// It gives no name, so the Disc is named after its identity, which is also its label. Compression is
	// on, so the compressible file is staged and the rest are read from their originals.
	cliResult(t, ctx, conn, new(entity.WriteArchiveMediaResponse), "archive", "write", "disc", decimal(archive.Job.Id), "--device", image, "--no-read-back", "--compression", "on")
	waitCLIJob(t, ctx, conn, archive.Job.Id, false)

	// The burned disc reports the facts that select the new Disc.
	facts := readDiscFacts(t, ctx, scripts["disc_info"], image)
	require.Equal(t, "iso9660", facts.Format)
	require.Equal(t, facts.Identity, facts.Label)
	listed := new(entity.ListMediaResponse)
	cliResult(t, ctx, conn, listed, "media", "list", "--kind", "disc")
	require.Len(t, listed.Media, 1)
	media := listed.Media[0]
	require.Equal(t, facts.Identity, media.Identity)
	require.Equal(t, media.Identity, media.Name)

	// The burned image holds the expected files whether or not a loop device is available: xorriso
	// extracts it without root, and the compressed copy decodes to its original.
	requireDiscImage(t, ctx, image, files)

	if !withLoop {
		return
	}

	// Verify reads every burned file back through the loop device and the bundled mount scripts.
	loop := sh("losetup", "-r", "--find", "--show", image)
	t.Cleanup(func() { _ = exec.Command("losetup", "-d", loop).Run() })
	require.NoError(t, os.Symlink(loop, reader))
	verify := scanMedium(t, ctx, conn, reader)
	progress := new(entity.GetScanJobProgressResponse)
	cliResult(t, ctx, conn, progress, "job", "progress", decimal(verify))
	require.Equal(t, media.Id, progress.MediaId)
	require.EqualValues(t, len(files), progress.MatchedCount)
	require.Zero(t, progress.DamagedCount+progress.MissingCount+progress.UnreadableCount)
	applyScan(t, ctx, conn, verify)
}

// requireDiscImage extracts the burned image with xorriso and compares its files with the expected
// ones, decoding a compressed copy (`.yatm.zst`) to the original it stands for.
func requireDiscImage(t *testing.T, ctx context.Context, image string, want map[string][]byte) {
	t.Helper()
	extracted := filepath.Join(t.TempDir(), "disc")
	require.NoError(t, os.Mkdir(extracted, 0o755))
	// Extracted directories keep the image's read-only modes, which would block the cleanup.
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+rwX", extracted).Run() })
	output, err := exec.CommandContext(ctx, "xorriso", "-osirrox", "on:auto_chmod_on", "-indev", image, "-extract", "/", extracted).CombinedOutput()
	require.NoError(t, err, "%s", output)

	got := map[string][]byte{}
	require.NoError(t, filepath.WalkDir(extracted, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		relative, err := filepath.Rel(extracted, name)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if original, ok := strings.CutSuffix(filepath.ToSlash(relative), ".yatm.zst"); ok {
			content, err = io.ReadAll(compression.NewStreamReader(bytes.NewReader(content)))
			relative = filepath.FromSlash(original)
		}
		got[filepath.ToSlash(relative)] = content
		return err
	}))
	// The Disc keeps each file under the Location's folder, which is not part of the expectation.
	var prefix string
	for name := range got {
		if before, ok := strings.CutSuffix(name, "docs/readme.txt"); ok {
			prefix = before
		}
	}
	trimmed := make(map[string][]byte, len(got))
	for name, content := range got {
		trimmed[strings.TrimPrefix(name, prefix)] = content
	}
	require.Equal(t, want, trimmed)
}
