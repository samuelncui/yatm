package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

// useDiscs replaces the configured Disc devices and their scripts.
func (e *Executor) useDiscs(scripts devicepkg.DiscScripts, devices ...string) {
	e.discs = devicepkg.NewDiscs(e.queue, devices, scripts, e.paths.Work)
}

// discSummary is the listing of one configured Disc device.
func (e *Executor) discSummary(device string) *entity.DeviceSummary {
	for _, summary := range e.discs.List(context.Background()) {
		if summary.Device == device {
			return summary
		}
	}
	return nil
}

type discFixture struct {
	exe     *Executor
	scripts devicepkg.DiscScripts
	device  string
	media   *library.Media
	target  *entity.ReadMediaTarget
	mounts  string
	unmount string
	// infoRuns counts the runs of the Info script a burn fixture made.
	infoRuns string
}

// setScripts stands in the Disc scripts of the fixture's device. A device handle opened before keeps the
// scripts it was opened with.
func (f *discFixture) setScripts(scripts devicepkg.DiscScripts) {
	f.scripts = scripts
	f.exe.useDiscs(scripts, f.device)
}

// newDiscFixture registers the image's Disc and stubs both scripts; the mount script copies a tree into
// MOUNT_POINT and records its environment, and the unmount script records and removes it.
func newDiscFixture(t *testing.T, mountBody, umountBody string) *discFixture {
	t.Helper()
	// Sessions create their mount point in the temporary directory; keep it inside the test's own.
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()
	device := disctest.WriteDisc(t, "2024-03-04-05-06-07-08", "PHOTOS")
	db := resourcetest.OpenCatalog(t)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	media, err := lib.CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_DISC, Identity: "2024-03-04-05-06-07-08", Profile: entity.NewDiscProfile("PHOTOS")})
	require.NoError(t, err)

	root := t.TempDir()
	f := &discFixture{device: device, media: media, mounts: filepath.Join(root, "mounts.log"), unmount: filepath.Join(root, "umounts.log")}
	mount := writeExecutorTestScript(t, "disc_mount", fmt.Sprintf(
		`echo "$DEVICE $MEDIA_FORMAT" >> %s
%s`, strconv.Quote(f.mounts), mountBody))
	umount := writeExecutorTestScript(t, "disc_umount", fmt.Sprintf(
		`echo "$DEVICE" >> %s
%s`, strconv.Quote(f.unmount), umountBody))
	f.exe = New(nil, lib, nil, nil, Paths{Work: t.TempDir()}, Scripts{}, nil)
	f.setScripts(devicepkg.DiscScripts{Info: disctest.DiscInfo(t), Mount: mount, Umount: umount})
	require.NoError(t, f.exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { f.exe.endAttempt(1) })
	f.target = &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}
	f.target.ExpectedMediaId, f.target.ExpectedIdentity, f.target.ExpectedProfile = media.ID, media.Identity, media.Profile
	return f
}

const (
	discFixtureMount = `mkdir -p "$MOUNT_POINT/sub"
printf one > "$MOUNT_POINT/a.txt"
printf two > "$MOUNT_POINT/sub/b.txt"`
	discFixtureUmount = `rm -rf "$MOUNT_POINT"/*`
)

func TestDiscReadSessionWalksAndUnmounts(t *testing.T) {
	ctx := context.Background()
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	session, err := openRead(ctx, f.exe.newAttemptFixture(1, nil, nil), f.target)
	require.NoError(t, err)
	require.Equal(t, f.media.ID, session.Media().ID)
	require.Equal(t, mediapkg.AccessRandom, session.Capabilities().Read)
	require.Equal(t, mediapkg.AccessSequential, session.Capabilities().Write)

	var paths []string
	require.NoError(t, session.WalkInventory(ctx, nil, func(entry *mediapkg.InventoryEntry) error {
		paths = append(paths, entry.Path)
		return nil
	}))
	sort.Strings(paths)
	require.Equal(t, []string{"a.txt", "sub/b.txt"}, paths)
	source, err := session.Source(mediapkg.ReadRequest{Path: "sub/b.txt"})
	require.NoError(t, err)
	content, err := os.ReadFile(source.Path)
	require.NoError(t, err)
	require.Equal(t, "two", string(content))
	_, err = session.Source(mediapkg.ReadRequest{Path: "../escape"})
	require.Error(t, err)

	mountPoint := filepath.Dir(source.Path)
	mountPoint = filepath.Dir(mountPoint)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
	require.NoDirExists(t, mountPoint)
	mounted, err := os.ReadFile(f.mounts)
	require.NoError(t, err)
	require.Equal(t, f.device+" iso9660\n", string(mounted))
	unmounted, err := os.ReadFile(f.unmount)
	require.NoError(t, err)
	require.Equal(t, f.device+"\n", string(unmounted))
}

func TestDiscReadSessionMountFailureUnmounts(t *testing.T) {
	f := newDiscFixture(t, "exit 1", discFixtureUmount)
	_, err := openRead(context.Background(), f.exe.newAttemptFixture(1, nil, nil), f.target)
	require.ErrorContains(t, err, "mount Disc failed")
	require.FileExists(t, f.unmount)
	f.exe.endAttempt(1)
	require.False(t, f.exe.discSummary(f.device).Busy)
}

func TestDiscReadSessionUnmountFailureRetainsDevice(t *testing.T) {
	ctx := context.Background()
	f := newDiscFixture(t, discFixtureMount, "exit 1")
	session, err := openRead(ctx, f.exe.newAttemptFixture(1, nil, nil), f.target)
	require.NoError(t, err)
	require.ErrorContains(t, finalizeErr(session.Finalize(ctx, nil)), "unmount Disc failed")
	f.exe.endAttempt(1)
	summary := f.exe.discSummary(f.device)
	require.True(t, summary.Busy)
	require.Contains(t, summary.Detail, "could not release this device")
}

func TestDiscReadSessionRejectsMismatchBeforeScripts(t *testing.T) {
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	other := disctest.WriteDisc(t, "2024-03-04-05-06-07-09", "OTHER")
	f.exe.useDiscs(f.scripts, other)
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: other}
	target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = f.target.ExpectedMediaId, f.target.ExpectedIdentity, f.target.ExpectedProfile
	_, err := openRead(context.Background(), f.exe.newAttemptFixture(1, nil, nil), target)
	require.ErrorContains(t, err, "is not the expected Media")
	require.NoFileExists(t, f.mounts)
	require.NoFileExists(t, f.unmount)
}

func TestDiscReadSessionNoDiscOrMissingDevice(t *testing.T) {
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	empty := filepath.Join(t.TempDir(), "empty.iso")
	require.NoError(t, os.WriteFile(empty, make([]byte, 1<<20), 0o600))
	for _, device := range []string{empty, filepath.Join(t.TempDir(), "missing")} {
		f.exe.useDiscs(f.scripts, device)
		target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: device}
		target.ExpectedMediaId, target.ExpectedIdentity, target.ExpectedProfile = f.target.ExpectedMediaId, f.target.ExpectedIdentity, f.target.ExpectedProfile
		_, err := openRead(context.Background(), f.exe.newAttemptFixture(1, nil, nil), target)
		require.Error(t, err, device)
		require.NoFileExists(t, f.mounts)
	}
}

func TestDiscReadSessionReportsTheCapacityIdentificationReports(t *testing.T) {
	// A read Session carries the identified capacity for a Scan to record; none leaves it unknown.
	ctx := context.Background()
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	attempt, err := f.exe.newAttempt(1, nil, nil, entity.MediaKind_MEDIA_KIND_DISC)
	require.NoError(t, err)
	backend, err := f.exe.backends().For(entity.MediaKind_MEDIA_KIND_DISC, nil)
	require.NoError(t, err)
	for _, capacity := range []int64{25_000_000_000, 0} {
		identified := &devicepkg.Identification{Identity: f.media.Identity, Format: "iso9660", CapacityBytes: capacity}
		session, err := backend.OpenRead(ctx, attempt, f.target, descriptorOf(f.media), identified)
		require.NoError(t, err)
		require.Equal(t, capacity, session.Media().CapacityBytes)
		require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
	}
}
