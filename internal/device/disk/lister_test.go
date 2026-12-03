package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const lsblkFixture = `{"blockdevices":[
 {"name":"sda","type":"disk","fstype":null,"maj:min":"8:0","children":[
  {"name":"sda1","type":"part","fstype":"vfat","maj:min":"8:1"},
  {"name":"sda2","type":"part","fstype":"ext4","maj:min":"8:2"}]},
 {"name":"sdb","type":"disk","fstype":"ext4","maj:min":"8:16"},
 {"name":"sdc","type":"disk","fstype":null,"maj:min":"8:32","children":[
  {"name":"sdc1","type":"part","fstype":"btrfs","maj:min":"8:33"},
  {"name":"sdc2","type":"part","fstype":"xfs","maj:min":"8:34"}]},
 {"name":"sdd","type":"disk","fstype":null,"maj:min":"8:48","children":[
  {"name":"sdd1","type":"part","fstype":"crypto_LUKS","maj:min":"8:49","children":[
   {"name":"cryptdata","type":"crypt","fstype":"ext4","maj:min":"253:1"}]}]},
 {"name":"sde","type":"disk","fstype":null,"maj:min":"8:64","children":[
  {"name":"sde1","type":"part","fstype":"zfs_member","maj:min":"8:65"},
  {"name":"sde9","type":"part","fstype":null,"maj:min":"8:73"}]},
 {"name":"sdf","type":"disk","fstype":"linux_raid_member","maj:min":"8:80","children":[
  {"name":"md0","type":"raid1","fstype":"ext4","maj:min":"9:0"}]},
 {"name":"sdg","type":"disk","fstype":"LVM2_member","maj:min":"8:96","children":[
  {"name":"vg-root","type":"lvm","fstype":"ext4","maj:min":"253:0"}]},
 {"name":"sdh","type":"disk","fstype":"ext4","maj:min":"8:112"},
 {"name":"loop0","type":"loop","fstype":"squashfs","maj:min":"7:0"},
 {"name":"sr0","type":"rom","fstype":"iso9660","maj:min":"11:0"},
 {"name":"zd0","type":"disk","fstype":null,"maj:min":"230:0"}]}`

const mountinfoFixture = `22 1 8:2 / / rw,relatime shared:1 - ext4 /dev/sda2 rw
30 22 8:1 / /boot/efi rw,relatime shared:7 - vfat /dev/sda1 rw
41 22 0:45 / /mnt/my\040disk rw,relatime shared:9 - btrfs /dev/sdc1 rw
42 22 8:34 / /mnt/b rw,relatime shared:10 - xfs /dev/sdc2 rw
43 22 0:25 / /run rw,nosuid shared:2 - tmpfs tmpfs rw
`

// fixtureLister builds sysfs, by-id and /dev fixtures for the lsblk output above. sdb has two by-id
// links, sdh has none, and zd0 has no device link in sysfs.
func fixtureLister(t *testing.T) *lister {
	t.Helper()
	root := t.TempDir()
	l := &lister{
		lsblk:     func(context.Context) ([]byte, error) { return []byte(lsblkFixture), nil },
		sysBlock:  filepath.Join(root, "sys"),
		mountinfo: filepath.Join(root, "mountinfo"),
		byID:      filepath.Join(root, "by-id"),
		devDir:    filepath.Join(root, "dev"),
	}

	for _, dir := range []string{l.byID, l.devDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.mountinfo, []byte(mountinfoFixture), 0o644); err != nil {
		t.Fatal(err)
	}

	sectors := map[string]string{"sda": "1000", "sdb": "2000", "sdc": "3000", "sdd": "4000", "sde": "5000", "sdf": "6000", "sdg": "7000", "sdh": "8000", "zd0": "9000"}
	for name, size := range sectors {
		dir := filepath.Join(l.sysBlock, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "size"), []byte(size+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if name != "zd0" {
			if err := os.MkdirAll(filepath.Join(dir, "device"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(l.devDir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	links := map[string]string{
		"ata-DISK_A":       "sda",
		"ata-DISK_A-part1": "sda1",
		"ata-DISK_B":       "sdb",
		"wwn-0x5000b":      "sdb",
		"ata-DISK_C":       "sdc",
		"ata-DISK_D":       "sdd",
		"ata-DISK_E":       "sde",
		"ata-DISK_F":       "sdf",
		"ata-DISK_G":       "sdg",
		"wwn-0x5000z":      "zd0",
	}
	for link, name := range links {
		if err := os.Symlink("../../"+name, filepath.Join(l.byID, link)); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func TestList(t *testing.T) {
	l := fixtureLister(t)
	byID := func(name string) string { return filepath.Join(l.byID, name) }

	want := []Disk{
		{Device: byID("ata-DISK_A"), CapacityBytes: 1000 * 512, State: MountedElsewhere, Detail: "mounted at /boot/efi, /", MountPoints: []string{"/boot/efi", "/"}},
		{Device: byID("ata-DISK_B"), CapacityBytes: 2000 * 512, State: Usable},
		{Device: byID("ata-DISK_C"), CapacityBytes: 3000 * 512, State: MountedElsewhere, Detail: "mounted at /mnt/my disk, /mnt/b", MountPoints: []string{"/mnt/my disk", "/mnt/b"}},
		{Device: byID("ata-DISK_D"), CapacityBytes: 4000 * 512, State: Claimed, Detail: "held by cryptdata"},
	}
	got, err := l.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("listed %+v, want %+v", got, want)
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("disk %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestCheckCanonicalizesAnyLink(t *testing.T) {
	l := fixtureLister(t)
	ctx := context.Background()

	for _, link := range []string{"ata-DISK_B", "wwn-0x5000b"} {
		got, err := l.Check(ctx, filepath.Join(l.byID, link))
		if err != nil {
			t.Fatalf("%s: %v", link, err)
		}
		if want := filepath.Join(l.byID, "ata-DISK_B"); got.Device != want || got.State != Usable {
			t.Errorf("%s resolved to %+v, want a usable %s", link, got, want)
		}
	}

	for _, link := range []string{"ata-DISK_E", "ata-DISK_F", "ata-DISK_G", "wwn-0x5000z", "ata-DISK_A-part1", "missing"} {
		if _, err := l.Check(ctx, filepath.Join(l.byID, link)); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: got %v, want ErrNotFound", link, err)
		}
	}
}

func TestListWithoutByID(t *testing.T) {
	l := fixtureLister(t)
	l.byID = filepath.Join(t.TempDir(), "absent")
	got, err := l.List(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("listed %+v, %v; want nothing", got, err)
	}
}

func TestExclusiveOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := exclusiveOpen(path); err != nil {
		t.Fatalf("exclusive open of an idle device: %v", err)
	}

	if err := exclusiveOpen(path + ".gone"); err == nil {
		t.Fatal("exclusive open of a missing device succeeded")
	}
}

func TestListDoesNotOpenDisks(t *testing.T) {
	l := fixtureLister(t)
	l.devDir = filepath.Join(t.TempDir(), "absent")

	got, err := l.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got[1].Device != filepath.Join(l.byID, "ata-DISK_B") || got[1].State != Usable {
		t.Fatalf("listed %+v, want the idle disk usable although no device can be opened", got)
	}
}

func TestCheckOpensOnlyAUsableDisk(t *testing.T) {
	l := fixtureLister(t)
	l.devDir = filepath.Join(t.TempDir(), "absent")
	ctx := context.Background()

	got, err := l.Check(ctx, filepath.Join(l.byID, "ata-DISK_B"))
	if err != nil || got.State != Claimed || got.Detail == "" {
		t.Fatalf("got %+v, %v; want a claimed disk with a reason", got, err)
	}

	got, err = l.Check(ctx, filepath.Join(l.byID, "ata-DISK_A"))
	if err != nil || got.State != MountedElsewhere {
		t.Fatalf("got %+v, %v; want the mounted disk reported without opening it", got, err)
	}
}

func TestCheckNamesTheMissingDevice(t *testing.T) {
	l := fixtureLister(t)
	_, err := l.Check(context.Background(), "/dev/disk/by-id/missing")
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "/dev/disk/by-id/missing") {
		t.Fatalf("got %v, want ErrNotFound naming the device", err)
	}
}

func TestListSkipsADiskUnpluggedMidListing(t *testing.T) {
	l := fixtureLister(t)
	if err := os.RemoveAll(filepath.Join(l.sysBlock, "sdb")); err != nil {
		t.Fatal(err)
	}

	got, err := l.List(context.Background())
	if err != nil || len(got) != 3 {
		t.Fatalf("listed %+v, %v; want the other three disks", got, err)
	}
}

func TestZeroStateIsUnknown(t *testing.T) {
	if (Disk{}).State != Unknown || Usable == Unknown {
		t.Fatalf("a Disk without a state must not be usable: %v", Disk{}.State)
	}
}

func TestMountinfoResolvesSourceLinks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(dir, "sdc1"), filepath.Join(dir, "by-uuid")
	if err := os.WriteFile(real, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	mountinfo := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(mountinfo, []byte("41 22 0:45 / /mnt/x rw shared:9 - btrfs "+link+" rw\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mounts, err := readMountinfo(mountinfo)
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts[real]) != 1 || mounts[real][0] != "/mnt/x" {
		t.Fatalf("mounts %v, want the resolved source mounted at /mnt/x", mounts)
	}
}

func TestLinkNamesContainingPartStillCount(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("../../sdx", filepath.Join(dir, "usb-Model-part-X")); err != nil {
		t.Fatal(err)
	}
	links, err := readByID(dir)
	if err != nil || len(links["sdx"]) != 1 {
		t.Fatalf("links %v, %v; want the whole-disk link kept", links, err)
	}
}

func TestPickLinkIsDeterministic(t *testing.T) {
	dir := t.TempDir()
	for _, link := range []string{"wwn-0x1", "usb-Z", "ata-B", "ata-A", "nvme-eui.0001"} {
		if err := os.Symlink("../../sdx", filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	links, err := readByID(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := links["sdx"][0]; got != "ata-A" {
		t.Fatalf("picked %s, want ata-A", got)
	}
	if last := links["sdx"][len(links["sdx"])-1]; !opaque(last) {
		t.Fatalf("last is %s, want an opaque link", last)
	}
}
