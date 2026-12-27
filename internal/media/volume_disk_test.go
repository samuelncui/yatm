package media

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

const (
	diskDevice   = "/dev/disk/by-id/ata-TEST_HDD_0001"
	diskName     = "ata-TEST_HDD_0001"
	diskIdentity = "0b5ae8f7-9a1c-4a06-8e3a-6a3d2f1b9c11"
)

// volumeKey is the lease key of a Hard disk, given any of its links.
func volumeKey(device string) string {
	if resolved, err := filepath.EvalSymlinks(device); err == nil {
		device = resolved
	}
	return devicepkg.VolumeKey(device)
}

// withRoom gives a write session the free space its filesystem may not have in a test.
func withRoom(session WriteSession) WriteSession {
	session.(*volumeWriteSession).available = 1 << 30
	return session
}

// checkingDisks is a disk provider that records whether the lease was held when it was asked to check.
type checkingDisks struct {
	volumetest.Disks
	queue *devicepkg.Queue
	held  []bool
	// afterCheck runs once the check returned, as a link may change right after it.
	afterCheck func()
	// afterSignatures runs once the disk's existing data was listed, as a link may change right after it.
	afterSignatures func()
}

func (c *checkingDisks) Check(ctx context.Context, device string) (disk.Disk, error) {
	c.held = append(c.held, c.queue.Held(volumeKey(device)))
	checked, err := c.Disks.Check(ctx, device)
	if c.afterCheck != nil {
		c.afterCheck()
	}
	return checked, err
}

// Signatures reads the stand-in lsblk and wipefs on PATH, as the machine's provider would run them.
func (c *checkingDisks) Signatures(ctx context.Context, device string) ([]disk.Signature, error) {
	signatures, err := disk.ListSignatures(ctx, device)
	if c.afterSignatures != nil {
		c.afterSignatures()
	}
	return signatures, err
}

type volumeDiskFixture struct {
	queue   *devicepkg.Queue
	backend *volumeTestBackend
	scripts *volumetest.Scripts
	// xattrProbe replaces the extended-attribute probe of the Volume Backend when set.
	xattrProbe func(string) error
	// hardDisks are the Info script and Script groups the Hard disks are served with.
	hardDisks devicepkg.HardDiskScripts
	served    *devicepkg.HardDisks
	disks     *checkingDisks
	data      string
	work      string
	log       *bytes.Buffer
	calls     string
	// leases are the leases of each attempt, by Job ID; registered are the Volumes the Library holds.
	leases     map[int64]*devicepkg.Leases
	registered map[string]*Descriptor
}

// newVolumeDiskFixture makes one HDD named diskDevice, holding an ext4 filesystem with diskIdentity,
// and the Hard disks served with the stand-in scripts as the only Script group. mutate may change the
// disk, the groups or the facts.
func newVolumeDiskFixture(t *testing.T, mutate func(*disk.Disk, *[]devicepkg.ScriptGroup, *volumetest.DiskFacts)) *volumeDiskFixture {
	t.Helper()
	s := volumetest.New(t)
	facts := volumetest.DiskFacts{Identity: diskIdentity, Format: "ext4", Label: "ARCHIVE", Type: "HDD", SerialNumber: "SN1", CapacityBytes: 8 << 40}
	listed := disk.Disk{Device: diskDevice, CapacityBytes: 8 << 40, State: disk.Usable}
	groups := []devicepkg.ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: s.Mount, Umount: s.Umount, Format: s.Format}}
	if mutate != nil {
		mutate(&listed, &groups, &facts)
	}

	f := &volumeDiskFixture{
		queue: devicepkg.NewQueue(), scripts: s, work: t.TempDir(), log: new(bytes.Buffer), calls: filepath.Join(s.Root, "group-calls"),
		leases: make(map[int64]*devicepkg.Leases), registered: make(map[string]*Descriptor),
	}
	f.data = s.AddDisk(t, diskName, facts)
	f.hardDisks = devicepkg.HardDiskScripts{Info: s.Info, Groups: groups}
	f.disks = &checkingDisks{Disks: volumetest.Disks{listed}, queue: f.queue}
	f.reconfigure()
	t.Cleanup(func() {
		for jobID := range f.leases {
			f.endAttempt(jobID)
		}
	})

	logger := logrus.New()
	logger.Out = f.log
	f.backend = &volumeTestBackend{fixture: f, jobID: 1, logger: logger}
	return f
}

// register makes the Library hold a Volume of identity.
func (f *volumeDiskFixture) register(identity string) {
	f.registered[identity] = &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Profile: entity.NewVolumeProfile("", false)}
}

// endAttempt releases the leases of the Job's attempt, as its end does.
func (f *volumeDiskFixture) endAttempt(jobID int64) {
	if leases := f.leases[jobID]; leases != nil {
		leases.Release()
		delete(f.leases, jobID)
	}
}

// volumeTestRequest is what a test asks of a Hard disk.
type volumeTestRequest struct {
	Device, ScriptGroup, ExpectedIdentity string
	// Format erases the disk first and names it the session's name.
	Format bool
}

// volumeTestBackend opens Volume Sessions as an attempt's flow does, from a request.
type volumeTestBackend struct {
	fixture *volumeDiskFixture
	jobID   int64
	logger  *logrus.Logger
}

func (b *volumeTestBackend) open(compression *Compression) (Backend, *Attempt) {
	f := b.fixture
	if f.leases[b.jobID] == nil {
		f.leases[b.jobID] = f.queue.NewLeases()
	}
	attempt := &Attempt{
		JobID: b.jobID, Leases: f.leases[b.jobID], Logger: b.logger, Work: f.work, Compression: compression,
		Media: func(_ context.Context, identity string) (*Descriptor, error) { return f.registered[identity], nil },
	}
	backend := newVolumeBackend(f.served)
	if f.xattrProbe != nil {
		backend.xattrProbe = f.xattrProbe
	}
	return backend, attempt
}

func (b *volumeTestBackend) newVolumeDiskReadSession(
	ctx context.Context, request volumeTestRequest, media *Descriptor, identified *devicepkg.Identification,
) (ReadSession, error) {
	backend, attempt := b.open(nil)
	return backend.OpenRead(ctx, attempt, &entity.ReadMediaTarget{Device: request.Device, ScriptGroup: request.ScriptGroup}, media, identified)
}

func (b *volumeTestBackend) newVolumeDiskWriteSession(
	ctx context.Context, request volumeTestRequest, name string, compression *Compression,
) (WriteSession, error) {
	backend, attempt := b.open(compression)
	target := &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND,
		Device: request.Device, ScriptGroup: request.ScriptGroup, Identity: request.ExpectedIdentity, Name: name,
	}
	if request.Format {
		target.Mode = entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT
	}
	return backend.OpenWrite(ctx, attempt, target)
}

// identify holds and identifies the fixture's disk as the attempt's flow does before it opens a Session.
func (f *volumeDiskFixture) identify(t *testing.T) *devicepkg.Identification {
	t.Helper()
	_, attempt := f.backend.open(nil)
	require.NoError(t, f.served.Acquire(t.Context(), attempt.Leases, diskDevice, nil))
	identified, err := f.served.Identify(t.Context(), attempt.Leases, diskDevice, f.backend.logger)
	require.NoError(t, err)
	return identified
}

// openWrite opens a write of an unrecorded Volume, whose Backend holds and identifies the disk;
// either step may refuse.
func (f *volumeDiskFixture) openWrite(ctx context.Context, request volumeTestRequest) (WriteSession, error) {
	return f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
}

// reconfigure serves the Hard disks again from the fixture's scripts and work directory, which a test
// changes after they were built. Open disks and their mount points are forgotten.
func (f *volumeDiskFixture) reconfigure() {
	f.served = devicepkg.NewHardDisks(f.queue, f.hardDisks, f.work)
	f.served.UseProvider(f.disks)
}

// useGroup replaces the first Script group of the served Hard disks.
func (f *volumeDiskFixture) useGroup(group devicepkg.ScriptGroup) {
	groups := slices.Clone(f.hardDisks.Groups)
	groups[0] = group
	f.hardDisks.Groups = groups
	f.reconfigure()
}

func (f *volumeDiskFixture) request() volumeTestRequest { return volumeTestRequest{Device: diskDevice} }

func (f *volumeDiskFixture) mountPoint() string {
	return filepath.Join(f.work, "volumes", diskIdentity)
}

// groupCalls returns what the scripts of a custom Script group logged.
func (f *volumeDiskFixture) groupCalls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.calls)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Fields(string(data))
}

// loggingGroup wraps the stand-in scripts in a group whose mount and unmount log their calls and
// first run the given bodies; a body that exits stops the script.
func (f *volumeDiskFixture) loggingGroup(t *testing.T, mountBody, umountBody string) devicepkg.ScriptGroup {
	t.Helper()
	logged := strconv.Quote(f.calls)
	return devicepkg.ScriptGroup{
		Name: "ext4", Types: []string{"HDD"},
		Mount:  writeTestScript(t, "mount", fmt.Sprintf("echo mount >> %s\n%s\nexec %s", logged, mountBody, f.scripts.Mount)),
		Umount: writeTestScript(t, "umount", fmt.Sprintf("echo umount >> %s\n%s\nexec %s", logged, umountBody, f.scripts.Umount)),
		Format: f.scripts.Format,
	}
}

func TestVolumeDiskReadMountsAndUnmounts(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	ctx := context.Background()
	require.NoError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	media := &Descriptor{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("SN1", false)}

	session, err := f.backend.newVolumeDiskReadSession(ctx, f.request(), media, f.identify(t))
	require.NoError(t, err)
	require.Equal(t, []bool{true}, f.disks.held, "the disk is checked under its lease")
	require.True(t, f.queue.Held(volumeKey(diskDevice)))
	_, err = os.Stat(f.mountPoint())
	require.NoError(t, err, "the stand-in links the mount point to the disk's data")

	var paths []string
	require.NoError(t, session.WalkInventory(ctx, nil, func(entry *InventoryEntry) error {
		paths = append(paths, entry.Path)
		return nil
	}))
	require.Equal(t, []string{"a.txt"}, paths)
	source, err := session.Source(ReadRequest{Path: "a.txt"})
	require.NoError(t, err)
	content, err := os.ReadFile(source.Path)
	require.NoError(t, err)
	require.Equal(t, "one", string(content))

	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
	require.NoDirExists(t, f.mountPoint())
	require.Equal(t, 1, f.scripts.InfoCalls(t), "one identification serves the whole attempt")
}

func TestVolumeDiskRefusesAnIdentityMismatchBeforeMounting(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	f.useGroup(f.loggingGroup(t, "", ""))
	media := &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "another-uuid", Profile: entity.NewVolumeProfile("", false)}

	_, err := f.backend.newVolumeDiskReadSession(context.Background(), f.request(), media, f.identify(t))
	require.ErrorContains(t, err, "is not the expected Media")
	require.Empty(t, f.groupCalls(t), "no script runs for the wrong disk")

	// A blank disk has no identity to match.
	f.scripts.AddDisk(t, diskName, volumetest.DiskFacts{Type: "HDD"})
	request := f.request()
	request.ExpectedIdentity = diskIdentity
	_, err = f.backend.newVolumeDiskWriteSession(context.Background(), request, "", nil)
	require.ErrorContains(t, err, "has no filesystem to mount")
	require.Empty(t, f.groupCalls(t))
	require.NoDirExists(t, f.mountPoint())
}

func TestVolumeDiskMountFailureRunsUnmount(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	f.useGroup(f.loggingGroup(t, "exit 1", ""))

	_, err := f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.ErrorContains(t, err, "mount Volume failed")
	require.Equal(t, []string{"mount", "umount"}, f.groupCalls(t))
	require.NoDirExists(t, f.mountPoint())

	// The unmount succeeded, so the disk is free again once the attempt ends.
	f.endAttempt(1)
	require.False(t, f.queue.Held(volumeKey(diskDevice)))
}

func TestVolumeDiskCanceledMountRunsUnmount(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	started := filepath.Join(t.TempDir(), "started")
	f.useGroup(f.loggingGroup(t, fmt.Sprintf("touch %s\nexec sleep 30", strconv.Quote(started)), ""))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// The unmount runs although the context that canceled the mount is done.
	_, err := f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", nil)
	require.ErrorContains(t, err, "mount Volume failed")
	require.Equal(t, []string{"mount", "umount"}, f.groupCalls(t))
	require.NoDirExists(t, f.mountPoint())
}

func TestVolumeDiskUnmountFailureRetainsTheDiskAndWithholdsThePublication(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	ctx := context.Background()
	f.useGroup(f.loggingGroup(t, "", "exit 1"))

	// A write session copies a file, then cannot unmount.
	session, err := f.backend.newVolumeDiskWriteSession(ctx, f.request(), "Photos", nil)
	require.NoError(t, err)
	require.Equal(t, "Photos", session.Media().Name)
	target, err := withRoom(session).Target("a.txt", 3)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(target.Path, []byte("one"), 0o644))
	result, err := session.Finalize(ctx, nil)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	require.ErrorContains(t, err, "unmount Volume failed")
	require.Nil(t, result, "a write whose unmount failed publishes nothing")

	// The disk stays leased as unavailable after the attempt ends, with the reason.
	f.endAttempt(1)
	require.True(t, f.queue.Held(volumeKey(diskDevice)))
	require.Contains(t, f.queue.Unavailable(volumeKey(diskDevice)), "could not release this disk")

	// A read that cannot unmount returns the error and retains the disk the same way.
	f = newVolumeDiskFixture(t, nil)
	f.useGroup(f.loggingGroup(t, "", "exit 1"))
	media := &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("SN1", false)}
	read, err := f.backend.newVolumeDiskReadSession(ctx, f.request(), media, f.identify(t))
	require.NoError(t, err)
	require.ErrorContains(t, finalizeErr(read.Finalize(ctx, nil)), "unmount Volume failed")
	f.endAttempt(1)
	require.True(t, f.queue.Held(volumeKey(diskDevice)))
}

func TestVolumeDiskRefusalsHappenUnderTheLease(t *testing.T) {
	for _, test := range []struct {
		name    string
		listed  disk.Disk
		failure string
	}{
		{name: "mounted elsewhere", listed: disk.Disk{State: disk.MountedElsewhere, Detail: "mounted at /mnt/other", MountPoints: []string{"/mnt/other"}}, failure: "mounted_at=\"/mnt/other\""},
		{name: "claimed", listed: disk.Disk{State: disk.Claimed, Detail: "held by cryptdata"}, failure: "held by cryptdata"},
		{name: "unknown state", listed: disk.Disk{}, failure: "state is unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newVolumeDiskFixture(t, func(listed *disk.Disk, groups *[]devicepkg.ScriptGroup, _ *volumetest.DiskFacts) {
				test.listed.Device, test.listed.CapacityBytes = listed.Device, listed.CapacityBytes
				*listed = test.listed
			})
			f.useGroup(f.loggingGroup(t, "", ""))

			_, err := f.openWrite(context.Background(), f.request())
			require.ErrorContains(t, err, test.failure)
			require.Equal(t, []bool{true}, f.disks.held)
			require.Empty(t, f.groupCalls(t), "a refused disk is neither mounted nor unmounted")
		})
	}
}

func TestVolumeDiskRecoversItsOwnLeftoverMount(t *testing.T) {
	f := newVolumeDiskFixture(t, func(listed *disk.Disk, _ *[]devicepkg.ScriptGroup, _ *volumetest.DiskFacts) {
		listed.State, listed.Detail = disk.MountedElsewhere, "mounted at leftover"
	})
	// The leftover mount is at this disk's own mount directory; a mount elsewhere is refused.
	f.disks.Disks[0].MountPoints = []string{f.mountPoint()}
	f.useGroup(f.loggingGroup(t, "", ""))
	require.NoError(t, os.MkdirAll(f.mountPoint(), 0o755))

	session, err := f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"umount", "mount"}, f.groupCalls(t), "the leftover is unmounted before mounting")
	require.Equal(t, 1, f.scripts.InfoCalls(t))
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)

	// Another mount of the same disk is refused with where it is.
	for _, mounts := range [][]string{{"/mnt/other"}, {f.mountPoint(), "/mnt/other"}, nil} {
		f.disks.Disks[0].MountPoints = mounts
		_, err = f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
		require.ErrorContains(t, err, "mounted elsewhere", mounts)
	}
	require.Equal(t, []string{"umount", "mount", "umount"}, f.groupCalls(t), "refusals ran no script")
}

func TestVolumeDiskRecordsTheFilesystemSizeAsCapacity(t *testing.T) {
	// The disk reports 8 TiB for the whole disk; a Volume's capacity is what the mounted filesystem measures.
	f := newVolumeDiskFixture(t, nil)
	ctx := context.Background()
	identified := f.identify(t)
	require.EqualValues(t, 8<<40, identified.CapacityBytes)
	total, _, err := filesystemCapacity(f.data)
	require.NoError(t, err)
	require.NotEqual(t, identified.CapacityBytes, total)

	session, err := f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", nil)
	require.NoError(t, err)
	require.Equal(t, total, session.Media().CapacityBytes)
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)

	// A read session of the Volume carries the same measurement for a Scan to record.
	media := &Descriptor{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("SN1", false)}
	read, err := f.backend.newVolumeDiskReadSession(ctx, f.request(), media, f.identify(t))
	require.NoError(t, err)
	require.Equal(t, total, read.Media().CapacityBytes)
	require.Zero(t, media.CapacityBytes, "the caller's descriptor is not changed")
	require.NoError(t, finalizeErr(read.Finalize(ctx, nil)))
}

func TestVolumeDiskWithoutUserXattrsWritesAsIs(t *testing.T) {
	ctx := context.Background()
	compressed := testCompression(compression.Zstd)

	// A filesystem that keeps user xattrs writes a compressed copy.
	f := newVolumeDiskFixture(t, nil)
	session, err := f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", compressed)
	require.NoError(t, err)
	require.True(t, session.Capabilities().SignatureCache)
	target, err := withRoom(session).Target("notes.txt", 1<<20)
	require.NoError(t, err)
	require.NotNil(t, target.Encoding)
	require.Equal(t, "notes.txt.yatm.zst", target.MediaPath)
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NotContains(t, f.log.String(), "no user extended attributes")

	// One that does not writes every copy as is, keeps no signature cache and says so.
	f = newVolumeDiskFixture(t, nil)
	f.xattrProbe = func(string) error { return syscall.ENOTSUP }
	session, err = f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", compressed)
	require.NoError(t, err)
	require.False(t, session.Capabilities().SignatureCache)
	target, err = withRoom(session).Target("notes.txt", 1<<20)
	require.NoError(t, err)
	require.Nil(t, target.Encoding)
	require.Equal(t, "notes.txt", target.MediaPath)
	require.Contains(t, f.log.String(), "no user extended attributes")
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)

	// Any other probe error fails the session and unmounts.
	f = newVolumeDiskFixture(t, nil)
	f.xattrProbe = func(string) error { return syscall.EACCES }
	f.useGroup(f.loggingGroup(t, "", ""))
	_, err = f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", compressed)
	require.ErrorIs(t, err, syscall.EACCES)
	require.Equal(t, []string{"mount", "umount"}, f.groupCalls(t))
	require.NoDirExists(t, f.mountPoint())
}

func TestVolumeDiskFormatsAndMountsTheNewFilesystem(t *testing.T) {
	ctx := context.Background()
	bin := volumetest.Host(t, []string{"sda1"}, map[string]string{
		diskName: `{"signatures":[{"device":"` + diskName + `","offset":"0x200","type":"gpt"}]}`,
		"sda1":   `{"signatures":[{"device":"sda1","offset":"0x438","type":"ext4","uuid":"1111-2222","label":"OLD"}]}`,
	})
	// The disk is blank for Linux, so only the signatures speak of old data.
	f := newVolumeDiskFixture(t, func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD", SerialNumber: "SN1", CapacityBytes: 8 << 40}
	})
	require.Empty(t, f.scripts.Identity(t, diskName))

	request := f.request()
	request.Format = true
	session, err := f.backend.newVolumeDiskWriteSession(ctx, request, "Photos", nil)
	require.NoError(t, err)
	formatted := f.scripts.Identity(t, diskName)
	require.NotEmpty(t, formatted)
	require.Equal(t, formatted, session.Media().Identity, "the Volume takes the new filesystem's identity")
	require.Equal(t, "Photos", session.Media().Name)
	require.Equal(t, 1, f.scripts.FormatCalls(t))
	require.Equal(t, 2, f.scripts.InfoCalls(t), "one identification before the format and one after it")
	_, err = os.Stat(filepath.Join(f.work, "volumes", formatted))
	require.NoError(t, err)

	// The disk and its partition were both probed, and the old signatures were logged.
	require.Equal(t, []string{"--no-act --json " + diskDevice, "--no-act --json /dev/sda1"}, volumetest.WipefsCalls(t, bin))
	require.Contains(t, f.log.String(), "1111-2222")
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)
	require.NoDirExists(t, filepath.Join(f.work, "volumes", formatted))
}

func TestVolumeDiskFormatRefusals(t *testing.T) {
	ctx := context.Background()
	blank := func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	}
	for _, test := range []struct {
		name       string
		partitions []string
		signatures map[string]string
		mutate     func(*disk.Disk, *[]devicepkg.ScriptGroup, *volumetest.DiskFacts)
		register   string
		failure    string
	}{
		{
			name:       "a partition that is a pool member",
			partitions: []string{"sda1"},
			signatures: map[string]string{"sda1": `{"signatures":[{"device":"sda1","type":"zfs_member","uuid":"9"}]}`},
			failure:    "another system's data",
		},
		{
			name:       "the disk itself is a RAID member",
			signatures: map[string]string{diskName: `{"signatures":[{"device":"x","type":"linux_raid_member"}]}`},
			failure:    "another system's data",
		},
		{
			name:       "a LUKS partition",
			partitions: []string{"sda1", "sda2"},
			signatures: map[string]string{"sda2": `{"signatures":[{"device":"sda2","type":"crypto_LUKS"}]}`},
			failure:    "another system's data",
		},
		{
			name:       "a registered Volume on a partition",
			partitions: []string{"sda1"},
			signatures: map[string]string{"sda1": `{"signatures":[{"device":"sda1","type":"ext4","uuid":"` + diskIdentity + `"}]}`},
			register:   diskIdentity,
			failure:    "registered Volume",
		},
		{
			name:     "a registered Volume the disk reports",
			mutate:   func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {},
			register: diskIdentity,
			failure:  "registered Volume",
		},
		{
			name: "no group recommended for the type",
			mutate: func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
				facts.Type, facts.Identity = "HM-SMR", ""
			},
			failure: "no Script group is recommended",
		},
		{
			name: "a group without a format script",
			mutate: func(_ *disk.Disk, groups *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
				(*groups)[0].Format, facts.Identity = "", ""
			},
			failure: "no format script",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			volumetest.Host(t, test.partitions, test.signatures)
			mutate := test.mutate
			if mutate == nil {
				mutate = blank
			}
			f := newVolumeDiskFixture(t, mutate)
			if test.register != "" {
				f.register(test.register)
			}

			request := f.request()
			request.Format = true
			_, err := f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
			require.ErrorContains(t, err, test.failure)
			require.Zero(t, f.scripts.FormatCalls(t), "a refused disk is not formatted")
			require.NoDirExists(t, f.mountPoint())
		})
	}
}

func TestVolumeDiskFormatFailures(t *testing.T) {
	ctx := context.Background()
	volumetest.Host(t, nil, nil)
	blank := func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	}

	// A failing format script fails the FORMAT before anything is mounted.
	f := newVolumeDiskFixture(t, blank)
	f.scripts.FailFormat(t)
	request := f.request()
	request.Format = true
	_, err := f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
	require.ErrorContains(t, err, "format Volume disk failed")
	require.Equal(t, 1, f.scripts.FormatCalls(t))
	require.Equal(t, 1, f.scripts.InfoCalls(t), "a failed format is not identified again")

	// A format that leaves no filesystem to identify fails too.
	f = newVolumeDiskFixture(t, func(listed *disk.Disk, groups *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		blank(listed, groups, facts)
		(*groups)[0].Format = writeTestScript(t, "format", "exit 0")
	})
	_, err = f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
	require.ErrorContains(t, err, "reports no filesystem")
	require.Equal(t, 2, f.scripts.InfoCalls(t))
	require.NoDirExists(t, filepath.Join(f.work, "volumes", diskIdentity))
}

// diskLink makes a by-id style link named after the fixture's disk to a node of its own, so the lease
// key is the node. The provider lists the disk by that link.
func (f *volumeDiskFixture) diskLink(t *testing.T) (link, node string) {
	t.Helper()
	dir := t.TempDir()
	node = filepath.Join(dir, "sdz")
	require.NoError(t, os.WriteFile(node, nil, 0o644))
	node, err := filepath.EvalSymlinks(node)
	require.NoError(t, err)
	link = filepath.Join(dir, diskName)
	require.NoError(t, os.Symlink(node, link))
	f.disks.Disks = volumetest.Disks{{Device: link, CapacityBytes: 8 << 40, State: disk.Usable}}
	return link, node
}

func TestVolumeDiskSharedIdentityWaitsForTheOtherDisk(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	f.useGroup(f.loggingGroup(t, "", ""))
	second := "/dev/disk/by-id/ata-TEST_HDD_0002"
	f.scripts.AddDisk(t, "ata-TEST_HDD_0002", volumetest.DiskFacts{Identity: diskIdentity, Format: "ext4", Type: "HDD"})
	f.disks.Disks = append(f.disks.Disks, disk.Disk{Device: second, State: disk.Usable})
	logger := logrus.New()
	logger.Out = f.log
	other := &volumeTestBackend{fixture: f, jobID: 2, logger: logger}

	// A clone of the disk waits for the first disk instead of mounting at its mount point.
	first, err := f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = other.newVolumeDiskWriteSession(ctx, volumeTestRequest{Device: second}, "", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []string{"mount"}, f.groupCalls(t), "the clone ran no script at the live mount")
	info, err := os.Lstat(f.mountPoint())
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink, "the first disk is still mounted")

	// Once the first attempt ends, the clone mounts.
	_, err = first.Finalize(context.Background(), nil)
	require.NoError(t, err)
	f.endAttempt(1)
	session, err := other.newVolumeDiskWriteSession(context.Background(), volumeTestRequest{Device: second}, "", nil)
	require.NoError(t, err)
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)
}

func TestVolumeDiskRelativeWorkMountsAtAnAbsolutePoint(t *testing.T) {
	t.Chdir(t.TempDir())
	f := newVolumeDiskFixture(t, nil)
	f.work = "work"
	f.reconfigure()
	absolute, err := filepath.Abs("work")
	require.NoError(t, err)
	absolute, err = filepath.EvalSymlinks(filepath.Dir(absolute))
	require.NoError(t, err)
	point := filepath.Join(absolute, "work", "volumes", diskIdentity)

	// The Volume's files are addressed below an absolute root.
	session, err := f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)
	target, err := withRoom(session).Target("a.txt", 3)
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(target.Path), target.Path)
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)

	// A leftover at the absolute path in the mount table is recognized.
	f.useGroup(f.loggingGroup(t, "", ""))
	f.disks.Disks[0].State, f.disks.Disks[0].MountPoints = disk.MountedElsewhere, []string{point}
	require.NoError(t, os.MkdirAll(point, 0o755))
	session, err = f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"umount", "mount"}, f.groupCalls(t))
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)
}

func TestVolumeDiskUnmountFailureRetainsTheLeasedKeyAfterTheLinkVanishes(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	link, node := f.diskLink(t)
	f.useGroup(f.loggingGroup(t, "", "exit 1"))

	session, err := f.backend.newVolumeDiskWriteSession(context.Background(), volumeTestRequest{Device: link}, "", nil)
	require.NoError(t, err)
	require.True(t, f.queue.Held("volume:"+node))

	// The disk is unplugged and udev removes its link before the unmount fails.
	require.NoError(t, os.Remove(link))
	_, err = session.Finalize(context.Background(), nil)
	require.ErrorIs(t, err, ErrFinalizeUnusable)
	f.endAttempt(1)
	require.True(t, f.queue.Held("volume:"+node))
	require.Contains(t, f.queue.Unavailable("volume:"+node), "could not release this disk")
	require.True(t, f.queue.Held("volume:"+diskIdentity), "the identity stays unavailable with the disk")
}

func TestVolumeDiskRefusesALinkThatMovedToAnotherDisk(t *testing.T) {
	ctx := context.Background()
	volumetest.Host(t, nil, nil)
	blank := func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	}

	// moved points the link at another node the next time the stand-in runs.
	flip := func(t *testing.T, f *volumeDiskFixture, link string, when string) {
		other := filepath.Join(t.TempDir(), "sdy")
		require.NoError(t, os.WriteFile(other, nil, 0o644))
		move := func() { require.NoError(t, exec.Command("ln", "-sfn", other, link).Run()) }
		switch when {
		case "check":
			f.disks.afterCheck = move
		case "identify":
			f.hardDisks.Info = writeTestScript(t, "info", fmt.Sprintf("ln -sfn %s %s\nexec %s", strconv.Quote(other), strconv.Quote(link), f.scripts.Info))
			f.reconfigure()
		}
	}

	for _, test := range []struct {
		when   string
		format bool
		mutate func(*disk.Disk, *[]devicepkg.ScriptGroup, *volumetest.DiskFacts)
	}{
		{when: "check"},
		{when: "identify"},
		{when: "identify", format: true, mutate: blank},
	} {
		t.Run(fmt.Sprintf("%s format=%v", test.when, test.format), func(t *testing.T) {
			f := newVolumeDiskFixture(t, test.mutate)
			link, _ := f.diskLink(t)
			f.useGroup(f.loggingGroup(t, "", ""))
			flip(t, f, link, test.when)

			request := volumeTestRequest{Device: link, Format: test.format}
			_, err := f.openWrite(ctx, request)
			require.ErrorContains(t, err, "no longer resolves to the leased disk")
			require.Empty(t, f.groupCalls(t), "no script runs for a disk that is not the leased one")
			require.Zero(t, f.scripts.FormatCalls(t))
		})
	}
}

func TestVolumeDiskFormatRechecksTheLinkBeforeErasing(t *testing.T) {
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	})
	link, _ := f.diskLink(t)
	other := filepath.Join(t.TempDir(), "sdy")
	require.NoError(t, os.WriteFile(other, nil, 0o644))
	f.disks.afterSignatures = func() { require.NoError(t, exec.Command("ln", "-sfn", other, link).Run()) }

	// The link moves after the disk was identified and its existing data listed, right before the erase.
	_, err := f.openWrite(context.Background(), volumeTestRequest{Device: link, Format: true})
	require.ErrorContains(t, err, "no longer resolves to the leased disk")
	require.Zero(t, f.scripts.FormatCalls(t), "nothing is formatted")
}

func TestVolumeDiskLeftoverRecoveryFinishesAfterCancellation(t *testing.T) {
	f := newVolumeDiskFixture(t, func(listed *disk.Disk, _ *[]devicepkg.ScriptGroup, _ *volumetest.DiskFacts) {
		listed.State = disk.MountedElsewhere
	})
	f.disks.Disks[0].MountPoints = []string{f.mountPoint()}
	started := filepath.Join(t.TempDir(), "started")
	f.useGroup(f.loggingGroup(t, "", fmt.Sprintf("touch %s\nsleep 0.3", strconv.Quote(started))))
	require.NoError(t, os.MkdirAll(f.mountPoint(), 0o755))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// The attempt is canceled while the leftover is unmounting; the unmount still completes, so the
	// disk is not retained.
	_, err := f.backend.newVolumeDiskWriteSession(ctx, f.request(), "", nil)
	require.Error(t, err)
	require.Equal(t, "umount", f.groupCalls(t)[0])
	f.endAttempt(1)
	require.False(t, f.queue.Held(volumeKey(diskDevice)))
}

func TestVolumeDiskNeverRecoversTheMountOfAnOpenSession(t *testing.T) {
	f := newVolumeDiskFixture(t, nil)
	f.useGroup(f.loggingGroup(t, "", ""))
	session, err := f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)

	// A second session of the same disk in this attempt sees its first mount, which is no leftover.
	f.disks.Disks[0].State, f.disks.Disks[0].MountPoints = disk.MountedElsewhere, []string{f.mountPoint()}
	_, err = f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.ErrorContains(t, err, "open session")
	require.Equal(t, []string{"mount"}, f.groupCalls(t))

	// After the first session ends the same mount is a leftover again.
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)
	session, err = f.backend.newVolumeDiskWriteSession(context.Background(), f.request(), "", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"mount", "umount", "umount", "mount"}, f.groupCalls(t))
	_, err = session.Finalize(context.Background(), nil)
	require.NoError(t, err)
}

func TestVolumeDiskFormatRefusesARegisteredIdentityItCreated(t *testing.T) {
	ctx := context.Background()
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	})
	f.register(diskIdentity)

	// A format script that fixes the UUID gives the blank disk a registered Volume's identity.
	report := filepath.Join(f.scripts.Root, diskName+".json")
	group := f.hardDisks.Groups[0]
	group.Format = writeTestScript(t, "format", fmt.Sprintf(
		`echo '{"identity":"%s","format":"ext4","type":"HDD"}' > %s`, diskIdentity, strconv.Quote(report)))
	f.useGroup(group)
	request := f.request()
	request.Format = true
	_, err := f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
	require.ErrorContains(t, err, "registered Volume")
	require.NoDirExists(t, f.mountPoint())
}

func TestVolumeDiskReadOffersTheSignatureCacheOnlyWithUserXattrs(t *testing.T) {
	ctx := context.Background()
	media := &Descriptor{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("SN1", false)}

	f := newVolumeDiskFixture(t, nil)
	session, err := f.backend.newVolumeDiskReadSession(ctx, f.request(), media, f.identify(t))
	require.NoError(t, err)
	require.True(t, session.Capabilities().SignatureCache)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))

	f = newVolumeDiskFixture(t, nil)
	f.xattrProbe = func(string) error { return syscall.ENOTSUP }
	session, err = f.backend.newVolumeDiskReadSession(ctx, f.request(), media, f.identify(t))
	require.NoError(t, err)
	require.False(t, session.Capabilities().SignatureCache)
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
}

func TestVolumeDiskCanceledFormatLeavesTheDiskAlone(t *testing.T) {
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, func(_ *disk.Disk, _ *[]devicepkg.ScriptGroup, facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD"}
	})
	started := filepath.Join(t.TempDir(), "started")
	group := f.hardDisks.Groups[0]
	group.Format = writeTestScript(t, "format", fmt.Sprintf("touch %s\nexec sleep 30", strconv.Quote(started)))
	f.useGroup(group)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// The canceled format fails the attempt before anything is mounted or published.
	request := f.request()
	request.Format = true
	_, err := f.backend.newVolumeDiskWriteSession(ctx, request, "", nil)
	require.ErrorContains(t, err, "format Volume disk failed")
	require.Equal(t, 1, f.scripts.InfoCalls(t), "a canceled format is not identified again")
	require.NoDirExists(t, filepath.Join(f.work, "volumes"))
}

func TestVolumeDiskReadInventoryReportsCompressedCopies(t *testing.T) {
	// The mounted Volume's read Session walks the disk like every mounted filesystem.
	f := newVolumeDiskFixture(t, nil)
	plain, stored := fillCompressedInventory(t, f.data)
	media := &Descriptor{ID: 7, Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("SN1", false)}

	session, err := f.backend.newVolumeDiskReadSession(t.Context(), f.request(), media, f.identify(t))
	require.NoError(t, err)
	requireCompressedInventory(t, session, plain, stored)
	require.NoError(t, finalizeErr(session.Finalize(t.Context(), nil)))
}
