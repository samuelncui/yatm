package transfer

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDevice is one block device of a fake sysfs tree.
type fakeDevice struct {
	number    string   // major:minor
	dir       string   // the device directory under devices/
	partition bool     // a partition writes the partition attribute
	slaves    []string // kernel names of the devices a dm or md device is built on
}

// fakeDevices is a machine with disks sda to sde and an NVMe disk; dm-0 is dm-crypt over sda2, dm-1 LVM
// over sdb1 and sdc, dm-2 dm-crypt over that LVM volume, and md0 RAID over sdd1 and sde1 with a partition.
var fakeDevices = map[string]fakeDevice{
	"sda":       {number: "8:0", dir: "pci0/host0/block/sda"},
	"sda1":      {number: "8:1", dir: "pci0/host0/block/sda/sda1", partition: true},
	"sda2":      {number: "8:2", dir: "pci0/host0/block/sda/sda2", partition: true},
	"sdb":       {number: "8:16", dir: "pci0/host1/block/sdb"},
	"sdb1":      {number: "8:17", dir: "pci0/host1/block/sdb/sdb1", partition: true},
	"sdc":       {number: "8:32", dir: "pci0/host2/block/sdc"},
	"sdd1":      {number: "8:49", dir: "pci0/host3/block/sdd/sdd1", partition: true},
	"sde1":      {number: "8:65", dir: "pci0/host4/block/sde/sde1", partition: true},
	"nvme0n1p1": {number: "259:1", dir: "pci1/nvme/nvme0/nvme0n1/nvme0n1p1", partition: true},
	"dm-0":      {number: "253:0", dir: "virtual/block/dm-0", slaves: []string{"sda2"}},
	"dm-1":      {number: "253:1", dir: "virtual/block/dm-1", slaves: []string{"sdb1", "sdc"}},
	"dm-2":      {number: "253:2", dir: "virtual/block/dm-2", slaves: []string{"dm-1"}},
	"md0":       {number: "9:0", dir: "virtual/block/md0", slaves: []string{"sdd1", "sde1"}},
	"md0p1":     {number: "259:2", dir: "virtual/block/md0/md0p1", partition: true},
}

// fakeMountinfo lists ext4 on sda1, ZFS datasets, btrfs, NFS, LTFS through FUSE, a filesystem on a device
// sysfs does not know and a tmpfs whose mount point has an escaped space.
const fakeMountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
30 22 0:40 / /tank rw shared:5 - zfs tank rw,xattr
31 30 0:41 / /tank/data rw shared:6 - zfs tank/data rw,xattr
32 22 0:42 / /srv/btrfs rw shared:7 - btrfs /dev/sdb1 rw,space_cache=v2
33 22 0:43 / /mnt/nfs rw shared:8 - nfs4 server:/export rw,vers=4.2
34 22 0:44 / /mnt/ltfs rw shared:9 - fuse ltfs rw,user_id=0,group_id=0
35 22 259:9 / /mnt/odd rw shared:10 - oddfs /dev/odd0 rw
36 22 0:45 / /mnt/my\040scratch rw shared:11 - tmpfs tmpfs rw
`

// newFakeLinux writes fakeDevices and fakeMountinfo under a temporary directory, with relative symlinks
// as the kernel writes them.
func newFakeLinux(t *testing.T) linuxSystem {
	t.Helper()
	root := t.TempDir()
	sys := linuxSystem{sysRoot: filepath.Join(root, "sys"), mountinfo: filepath.Join(root, "mountinfo")}
	devices := filepath.Join(sys.sysRoot, "devices")
	link := func(target, name string) {
		rel, err := filepath.Rel(filepath.Dir(name), target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, name); err != nil {
			t.Fatal(err)
		}
	}

	// Create every device directory first, so slaves links have targets.
	for _, dev := range fakeDevices {
		dir := filepath.Join(devices, dev.dir)
		if err := os.MkdirAll(filepath.Join(dir, "slaves"), 0o755); err != nil {
			t.Fatal(err)
		}
		if dev.partition {
			if err := os.WriteFile(filepath.Join(dir, "partition"), []byte("1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Link the slaves of dm and md devices and every device number under dev/block.
	if err := os.MkdirAll(filepath.Join(sys.sysRoot, "dev", "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dev := range fakeDevices {
		dir := filepath.Join(devices, dev.dir)
		for _, slave := range dev.slaves {
			link(filepath.Join(devices, fakeDevices[slave].dir), filepath.Join(dir, "slaves", slave))
		}
		link(dir, filepath.Join(sys.sysRoot, "dev", "block", dev.number))
	}
	if err := os.WriteFile(sys.mountinfo, []byte(fakeMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	return sys
}

// fakeGrouper returns a Grouper over a fixed table of paths and devices; a path outside the table does
// not exist. It counts how often each device is resolved.
func fakeGrouper(devs map[string]uint64, resolve func(path string, dev uint64) (Group, error)) (*Grouper, map[uint64]int) {
	resolved := make(map[uint64]int)
	device := func(path string) (uint64, error) {
		dev, ok := devs[path]
		if !ok {
			return 0, &fs.PathError{Op: "stat", Path: path, Err: fs.ErrNotExist}
		}
		return dev, nil
	}
	return newGrouper(device, func(path string, dev uint64) (Group, error) {
		resolved[dev]++
		return resolve(path, dev)
	}), resolved
}

// linuxDev encodes major:minor for the fake Linux Grouper.
func linuxDev(major, minor uint32) uint64 { return uint64(major)<<32 | uint64(minor) }

func TestLinuxGroupWholeDisks(t *testing.T) {
	sys := newFakeLinux(t)

	// Each device resolves to its whole disks.
	for _, tc := range []struct {
		major, minor uint32
		key, desc    string
	}{
		{8, 0, "disk:sda", "disk sda"},
		{8, 1, "disk:sda", "disk sda (via sda1)"},
		{253, 0, "disk:sda", "disk sda (via dm-0)"},
		{253, 1, "disk:sdb,sdc", "disks sdb, sdc (via dm-1)"},
		{253, 2, "disk:sdb,sdc", "disks sdb, sdc (via dm-2)"},
		{9, 0, "disk:sdd,sde", "disks sdd, sde (via md0)"},
		{259, 2, "disk:sdd,sde", "disks sdd, sde (via md0p1)"},
		{259, 1, "disk:nvme0n1", "disk nvme0n1 (via nvme0n1p1)"},
	} {
		group, err := sys.group("/data", tc.major, tc.minor)
		if err != nil {
			t.Fatalf("%d:%d: %v", tc.major, tc.minor, err)
		}
		if group.Key != tc.key || group.Description != tc.desc {
			t.Errorf("%d:%d grouped as %+v, want key %q, description %q", tc.major, tc.minor, group, tc.key, tc.desc)
		}
	}

	// Paths on one disk share a group, paths on different disks do not, and each device resolves once.
	devs := map[string]uint64{
		"/data/a":   linuxDev(8, 1),   // sda1
		"/data/b":   linuxDev(253, 0), // dm-crypt over sda2
		"/backup/c": linuxDev(8, 17),  // sdb1
		"/pool/d":   linuxDev(253, 1), // LVM over sdb1 and sdc
		"/raid/e":   linuxDev(9, 0),   // md0 over sdd1 and sde1
	}
	grouper, resolved := fakeGrouper(devs, func(path string, dev uint64) (Group, error) {
		return sys.group(path, uint32(dev>>32), uint32(dev))
	})
	key := func(path string) string {
		group, err := grouper.Group(path)
		if err != nil {
			t.Fatalf("group %s: %v", path, err)
		}
		return group.Key
	}
	if key("/data/a") != key("/data/b") {
		t.Error("two partitions of sda form different groups")
	}
	if key("/data/a/new/file") != key("/data/a") {
		t.Error("a path not yet created does not take its parent's group")
	}
	for _, other := range []string{"/backup/c", "/pool/d", "/raid/e"} {
		if key("/data/a") == key(other) {
			t.Errorf("sda shares a group with %s", other)
		}
	}
	if key("/backup/c") == key("/pool/d") {
		t.Error("sdb alone shares a group with LVM over sdb and sdc")
	}
	for dev, count := range resolved {
		if count != 1 {
			t.Errorf("device %d:%d resolved %d times, want once", dev>>32, uint32(dev), count)
		}
	}
}

func TestDarwinGroupAPFSContainer(t *testing.T) {
	mounts := map[uint64]darwinMount{
		1: {from: "/dev/disk3s1s1", fstype: "apfs", on: "/"},
		2: {from: "/dev/disk3s5", fstype: "apfs", on: "/System/Volumes/Data"},
		3: {from: "/dev/disk4s2", fstype: "apfs", on: "/Volumes/Backup"},
		4: {from: "/dev/disk5s1", fstype: "hfs", on: "/Volumes/Old"},
	}
	devs := map[string]uint64{"/usr/bin": 1, "/Users/a": 2, "/Volumes/Backup/b": 3, "/Volumes/Old/c": 4}
	grouper, _ := fakeGrouper(devs, func(_ string, dev uint64) (Group, error) { return darwinGroup(mounts[dev]), nil })

	// Volumes of one APFS container share a group; another disk forms its own.
	groups := make(map[string]Group)
	for path := range devs {
		group, err := grouper.Group(path)
		if err != nil {
			t.Fatal(err)
		}
		groups[path] = group
	}
	want := map[string]Group{
		"/usr/bin":          {Key: "disk:disk3", Description: "APFS container disk3 (via disk3s1s1)"},
		"/Users/a":          {Key: "disk:disk3", Description: "APFS container disk3 (via disk3s5)"},
		"/Volumes/Backup/b": {Key: "disk:disk4", Description: "APFS container disk4 (via disk4s2)"},
		"/Volumes/Old/c":    {Key: "disk:disk5", Description: "disk disk5 (via disk5s1)"},
	}
	for path, group := range want {
		if groups[path] != group {
			t.Errorf("%s grouped as %+v, want %+v", path, groups[path], group)
		}
	}
}

func TestGroupFallbackPerMountPoint(t *testing.T) {
	// Linux: anonymous devices and devices sysfs cannot resolve group by the mount point containing them.
	sys := newFakeLinux(t)
	for _, tc := range []struct {
		path         string
		major, minor uint32
		key, why     string
	}{
		{"/tank/data/x", 0, 41, "mount:/tank/data", "zfs from tank/data, not on a single disk"},
		{"/tank/other", 0, 40, "mount:/tank", "zfs from tank, not on a single disk"},
		{"/tank/datax/y", 0, 40, "mount:/tank", "zfs from tank, not on a single disk"},
		{"/srv/btrfs/subvolume/z", 0, 50, "mount:/srv/btrfs", "btrfs from /dev/sdb1, not on a single disk"},
		{"/mnt/nfs/a", 0, 43, "mount:/mnt/nfs", "nfs4 from server:/export, not on a single disk"},
		{"/mnt/ltfs/a", 0, 44, "mount:/mnt/ltfs", "fuse from ltfs, not on a single disk"},
		{"/mnt/odd/a", 259, 9, "mount:/mnt/odd", "oddfs from /dev/odd0, device 259:9 not resolved in sysfs"},
		{"/mnt/my scratch/a", 0, 45, "mount:/mnt/my scratch", "tmpfs from tmpfs, not on a single disk"},
	} {
		group, err := sys.group(tc.path, tc.major, tc.minor)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		point := strings.TrimPrefix(tc.key, "mount:")
		if group.Key != tc.key || !strings.HasPrefix(group.Description, "mount point "+point+" ("+tc.why) ||
			!strings.HasSuffix(group.Description, "; one group per mount point)") {
			t.Errorf("%s grouped as %+v, want key %q because %q", tc.path, group, tc.key, tc.why)
		}
	}

	// macOS: any source that is not a local disk groups by its mount point.
	for _, m := range []darwinMount{
		{from: "//user@server/share", fstype: "smbfs", on: "/Volumes/share"},
		{from: "server:/export", fstype: "nfs", on: "/Volumes/nfs"},
		{from: "ltfs", fstype: "macfuse", on: "/Volumes/LTFS"},
		{from: "devfs", fstype: "devfs", on: "/dev"},
		{from: "map auto_home", fstype: "autofs", on: "/System/Volumes/Data/home"},
		{from: "/dev/disk7s1@snapshot", fstype: "oddfs", on: "/Volumes/odd"},
	} {
		want := Group{
			Key:         "mount:" + m.on,
			Description: "mount point " + m.on + " (" + m.fstype + " from " + m.from + ", not on a local disk; one group per mount point)",
		}
		if group := darwinGroup(m); group != want {
			t.Errorf("%+v grouped as %+v, want %+v", m, group, want)
		}
	}
}

// TestNewGrouperLocal groups real paths of this machine: a directory and a file not yet created in it
// share one group.
func TestNewGrouperLocal(t *testing.T) {
	grouper := NewGrouper()
	dir := t.TempDir()
	group, err := grouper.Group(dir)
	if err != nil {
		t.Fatal(err)
	}
	if group.Key == "" || group.Description == "" {
		t.Fatalf("empty group %+v", group)
	}
	child, err := grouper.Group(filepath.Join(dir, "not", "yet", "written"))
	if err != nil {
		t.Fatal(err)
	}
	if child != group {
		t.Errorf("a path not yet created grouped as %+v, its directory as %+v", child, group)
	}
	t.Logf("%s: %s", dir, group.Description)
}
