package device

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/stretchr/testify/require"
)

const (
	testDisk     = "/dev/disk/by-id/ata-TEST_HDD_0001"
	testDiskName = "ata-TEST_HDD_0001"
	testIdentity = "0b5ae8f7-9a1c-4a06-8e3a-6a3d2f1b9c11"
)

// standInDisks lists made-up disks and reports no signatures.
type standInDisks struct{ volumetest.Disks }

func (standInDisks) Signatures(context.Context, string) ([]disk.Signature, error) { return nil, nil }

type hardDiskFixture struct {
	scripts *volumetest.Scripts
	queue   *Queue
	disks   *HardDisks
	listed  *standInDisks
	leases  *Leases
}

// newHardDiskFixture makes one HDD named testDisk holding an ext4 filesystem with testIdentity, served with
// the stand-in scripts as the only Script group.
func newHardDiskFixture(t *testing.T) *hardDiskFixture {
	t.Helper()
	s := volumetest.New(t)
	s.AddDisk(t, testDiskName, volumetest.DiskFacts{Identity: testIdentity, Format: "ext4", Label: "ARCHIVE", Type: "HDD", SerialNumber: "SN1", CapacityBytes: 8 << 40})
	queue := NewQueue()
	groups := []ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: s.Mount, Umount: s.Umount, Format: s.Format}}
	f := &hardDiskFixture{
		scripts: s, queue: queue, leases: queue.NewLeases(),
		disks:  NewHardDisks(queue, HardDiskScripts{Info: s.Info, Groups: groups}, t.TempDir()),
		listed: &standInDisks{Disks: volumetest.Disks{{Device: testDisk, CapacityBytes: 8 << 40, State: disk.Usable}}},
	}
	f.disks.UseProvider(f.listed)
	t.Cleanup(f.leases.Release)
	return f
}

func TestScriptGroupSelection(t *testing.T) {
	ext4 := ScriptGroup{Name: "ext4", Types: []string{"HDD", "SSD"}, Format: "/f"}
	smr := ScriptGroup{Name: "smr", Types: []string{"HM-SMR"}}
	for _, test := range []struct {
		name      string
		groups    []ScriptGroup
		requested string
		typ       string
		format    bool
		want      string
		failure   string
	}{
		{name: "requested wins", groups: []ScriptGroup{ext4, smr}, requested: "smr", typ: "HDD", want: "smr"},
		{name: "recommended for the type", groups: []ScriptGroup{ext4, smr}, typ: "HM-SMR", want: "smr"},
		{name: "the only group", groups: []ScriptGroup{smr}, typ: "HDD", want: "smr"},
		{name: "the only group for an unknown type", groups: []ScriptGroup{ext4}, want: "ext4"},
		{name: "ambiguous", groups: []ScriptGroup{ext4, smr}, typ: "NVMe", failure: "several Script groups"},
		{name: "unknown name", groups: []ScriptGroup{ext4}, requested: "zfs", failure: "not configured"},
		{name: "no groups", failure: "no Script group is configured"},
		{name: "format by type", groups: []ScriptGroup{smr, ext4}, typ: "SSD", format: true, want: "ext4"},
		{name: "format never takes the only group", groups: []ScriptGroup{ext4}, typ: "HM-SMR", format: true, failure: "no Script group is recommended"},
		{name: "format names a group that lists the type", groups: []ScriptGroup{ext4, smr}, requested: "ext4", typ: "HDD", format: true, want: "ext4"},
		{name: "format refuses a named group of another type", groups: []ScriptGroup{ext4, smr}, requested: "smr", typ: "HDD", format: true, failure: "does not list the disk type"},
		{name: "format needs the format script", groups: []ScriptGroup{smr}, typ: "HM-SMR", format: true, failure: "no format script"},
		{name: "format of an unknown type", groups: []ScriptGroup{ext4}, format: true, failure: "no Script group is recommended"},
	} {
		t.Run(test.name, func(t *testing.T) {
			group, err := selectGroup(test.groups, test.requested, test.typ, test.format)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, group.Name)
		})
	}
}

func TestHardDisksListSaysWhyARetainedDiskIsBusy(t *testing.T) {
	f := newHardDiskFixture(t)
	key := hardDiskKey(testDisk)

	// A disk another Job leased is busy and keeps the provider's detail.
	release, acquired := f.queue.TryAcquire(key)
	require.True(t, acquired)
	listed := f.disks.List(context.Background())
	require.Len(t, listed, 1)
	require.True(t, listed[0].Busy)
	require.Empty(t, listed[0].Detail)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_VOLUME, listed[0].Kind)

	// A retained disk reports the retention reason.
	f.queue.MarkUnavailable(key, "Volume cleanup failed; disk retained for investigation")
	listed = f.disks.List(context.Background())
	require.Equal(t, "Volume cleanup failed; disk retained for investigation", listed[0].Detail)
	release()
}

func TestHardDisksIdentifyReportsTheDiskUnderItsLease(t *testing.T) {
	f := newHardDiskFixture(t)
	ctx := context.Background()
	require.NoError(t, f.disks.Acquire(ctx, f.leases, testDisk, nil))

	identified, err := f.disks.Identify(ctx, f.leases, testDisk, nil)
	require.NoError(t, err)
	require.Equal(t, &Identification{
		Identity: testIdentity, Type: "HDD", SerialNumber: "SN1", Label: "ARCHIVE", Format: "ext4", CapacityBytes: 8 << 40,
		Disk: &disk.Disk{Device: testDisk, CapacityBytes: 8 << 40, State: disk.Usable}, DiskKey: hardDiskKey(testDisk),
	}, identified)

	// A suggested name is the identification's, trimmed; the identity names a record when there is none,
	// and a name the Library would refuse is no suggestion.
	require.Equal(t, testIdentity, identified.DefaultName())
	for suggested, want := range map[string]string{" Model SN1 ": "Model SN1", "a/b": "", "": ""} {
		f.scripts.AddDisk(t, testDiskName, volumetest.DiskFacts{Identity: testIdentity, Format: "ext4", Type: "HDD", Name: suggested})
		named, err := f.disks.Identify(ctx, f.leases, testDisk, nil)
		require.NoError(t, err, suggested)
		require.Equal(t, want, named.Name, suggested)
		if want == "" {
			want = testIdentity
		}
		require.Equal(t, want, named.DefaultName(), suggested)
	}

	// A blank disk reports an empty identity, which is not an error.
	f.scripts.AddDisk(t, testDiskName, volumetest.DiskFacts{Type: "HDD"})
	identified, err = f.disks.Identify(ctx, f.leases, testDisk, nil)
	require.NoError(t, err)
	require.Empty(t, identified.Identity)

	// A report the contract does not allow fails the identification.
	for name, report := range map[string]string{
		"missing identity":      `{"format":"ext4"}`,
		"identity without type": `{"identity":"` + testIdentity + `"}`,
		"identity with a slash": `{"identity":"a/b","format":"ext4"}`,
		"negative capacity":     `{"identity":"","capacity_bytes":-1}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.scripts.Root, testDiskName+".json"), []byte(report), 0o644), name)
		_, err = f.disks.Identify(ctx, f.leases, testDisk, nil)
		require.Error(t, err, name)
	}

	// Without the Info script nothing identifies a disk.
	noInfo := NewHardDisks(f.queue, HardDiskScripts{Groups: []ScriptGroup{{Name: "ext4"}}}, t.TempDir())
	noInfo.UseProvider(f.listed)
	_, err = noInfo.Identify(ctx, f.leases, testDisk, nil)
	require.ErrorContains(t, err, "scripts.volume.info")
}

func TestHardDisksLeaseTheCanonicalDisk(t *testing.T) {
	f := newHardDiskFixture(t)
	ctx := context.Background()
	real := filepath.Join(t.TempDir(), "sda")
	require.NoError(t, os.WriteFile(real, nil, 0o644))
	real, err := filepath.EvalSymlinks(real)
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "by-id")
	require.NoError(t, os.Symlink(real, link))
	f.listed.Disks = append(f.listed.Disks, disk.Disk{Device: link, State: disk.Usable})

	require.NoError(t, f.disks.Acquire(ctx, f.leases, link, nil))
	require.True(t, f.queue.Held(VolumeKey(real)))
	require.Equal(t, VolumeKey(real), hardDiskKey(link))

	// An unknown disk and a missing group configuration are refused; the request checks refuse an
	// empty device before it reaches the device layer.
	_, err = f.disks.Identify(ctx, f.leases, "/dev/disk/by-id/ata-OTHER", nil)
	require.ErrorIs(t, err, disk.ErrNotFound)
	noGroups := NewHardDisks(f.queue, HardDiskScripts{Info: f.scripts.Info}, t.TempDir())
	require.ErrorContains(t, noGroups.Acquire(ctx, f.leases, link, nil), "no Script group is configured")

	// A disk this attempt did not lease is refused, as a link that moved to another disk is.
	other := f.queue.NewLeases()
	t.Cleanup(other.Release)
	_, err = f.disks.Identify(ctx, other, link, nil)
	require.ErrorContains(t, err, "no longer resolves to the leased disk")
}

func TestHardDisksInspectLeasesWithoutWaiting(t *testing.T) {
	f := newHardDiskFixture(t)
	ctx := context.Background()

	inspection, err := f.disks.Inspect(ctx, testDisk)
	require.NoError(t, err)
	require.Equal(t, testIdentity, inspection.Identification.Identity)
	require.Equal(t, "ext4", inspection.ScriptGroup)
	require.False(t, f.queue.Held(hardDiskKey(testDisk)), "the inspection gives the lease back")

	release, acquired := f.queue.TryAcquire(hardDiskKey(testDisk))
	require.True(t, acquired)
	defer release()
	_, err = f.disks.Inspect(ctx, testDisk)
	require.ErrorContains(t, err, "is busy")
}
