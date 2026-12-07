package device

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// volumeScriptHost is a fake host for the bundled Volume scripts: a disk at DEVICE reached through a
// by-id link, a sysfs tree, and stand-ins for the host tools that log their calls.
type volumeScriptHost struct {
	t      *testing.T
	root   string
	bin    string
	disk   string
	device string
	calls  string
}

func newVolumeScriptHost(t *testing.T) *volumeScriptHost {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	h := &volumeScriptHost{t: t, root: root, bin: filepath.Join(root, "bin"), disk: filepath.Join(root, "dev", "sda"), device: filepath.Join(root, "dev", "disk", "by-id", "ata-DISK_1"), calls: filepath.Join(root, "calls.log")}
	require.NoError(t, os.MkdirAll(h.bin, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(h.device), 0o755))
	require.NoError(t, os.WriteFile(h.disk, nil, 0o644))
	require.NoError(t, os.Symlink(h.disk, h.device))
	require.NoError(t, os.WriteFile(h.calls, nil, 0o644))
	return h
}

// stub installs a host tool that logs its arguments and then runs body.
func (h *volumeScriptHost) stub(name, body string) {
	h.t.Helper()
	writeTestScriptAt(h.t, filepath.Join(h.bin, name), fmt.Sprintf("echo %s \"$*\" >> %s\n%s", name, strconv.Quote(h.calls), body))
}

// echoStub installs a host tool that prints output and exits with status.
func (h *volumeScriptHost) echoStub(name, output string, status int) {
	h.t.Helper()
	data := filepath.Join(h.bin, name+".out")
	require.NoError(h.t, os.WriteFile(data, []byte(output), 0o644))
	h.stub(name, fmt.Sprintf("cat %s\nexit %d", strconv.Quote(data), status))
}

func (h *volumeScriptHost) sysfs(file, value string) {
	h.t.Helper()
	path := filepath.Join(h.root, "sys", "block", "sda", "queue", file)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(h.t, os.WriteFile(path, []byte(value+"\n"), 0o644))
}

func (h *volumeScriptHost) run(script string, env ...string) (string, error) {
	h.t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "scripts", "volume", script))
	require.NoError(h.t, err)
	cmd := exec.Command(path)
	cmd.Env = append([]string{"PATH=" + h.bin + ":/usr/bin:/bin", "SYSFS=" + filepath.Join(h.root, "sys"), "DEVICE=" + h.device}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// lines returns the logged calls, one per line.
func (h *volumeScriptHost) lines() []string {
	h.t.Helper()
	data, err := os.ReadFile(h.calls)
	require.NoError(h.t, err)
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func (h *volumeScriptHost) called(name string) bool {
	for _, line := range h.lines() {
		if strings.HasPrefix(line, name+" ") || line == name {
			return true
		}
	}
	return false
}

const ext4Facts = "DEVNAME=/dev/sda\nUUID=7c3b1a52-0c7e-4a43-9b5e-1f0d2e8a9c11\nLABEL=Archive\\ 01\nTYPE=ext4\nUSAGE=filesystem\n"

func TestBundledVolumeInfoScriptReportsTheDisk(t *testing.T) {
	type report struct {
		Identity        string `json:"identity"`
		Format          string `json:"format"`
		Label           string `json:"label"`
		Type            string `json:"type"`
		SerialNumber    string `json:"serial_number"`
		Name            string `json:"name"`
		SequentialWrite bool   `json:"sequential_write"`
		CapacityBytes   int64  `json:"capacity_bytes"`
	}
	for _, test := range []struct {
		name       string
		diskFacts  string
		diskStatus int
		partFacts  string
		partStatus int
		layout     string
		zoned      string
		rotational string
		serial     string
		model      string
		size       string
		unreadable bool // the disk is a directory, so reading it fails
		want       report
		wantErr    bool
	}{
		{
			name: "a whole-disk filesystem on a hard disk", diskFacts: ext4Facts, layout: "/dev/sda disk\n", rotational: "1", zoned: "none", serial: "  WD-SER1 ", model: "WDC  WD40EFRX   ", size: "4000787030016",
			want: report{Identity: "7c3b1a52-0c7e-4a43-9b5e-1f0d2e8a9c11", Format: "ext4", Label: "Archive 01", Type: "HDD", SerialNumber: "WD-SER1", Name: "WDC_WD40EFRX_WD-SER1", CapacityBytes: 4000787030016},
		},
		{
			name: "a model without a serial number suggests no name", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", model: "WDC WD40EFRX", size: "100",
			want: report{Identity: "u1", Format: "ext4", Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a serial number without a model suggests no name", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", serial: "S1", size: "100",
			want: report{Identity: "u1", Format: "ext4", Type: "HDD", SerialNumber: "S1", CapacityBytes: 100},
		},
		{
			name: "a host-managed SMR disk", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", zoned: "host-managed", size: "100",
			want: report{Identity: "u1", Format: "ext4", Type: "HM-SMR", SequentialWrite: true, CapacityBytes: 100},
		},
		{
			name: "a solid-state disk", diskFacts: "UUID=u1\nTYPE=xfs\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "0", size: "100",
			want: report{Identity: "u1", Format: "xfs", Type: "SSD", CapacityBytes: 100},
		},
		{
			name: "an unknown disk type is left out", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", size: "100",
			want: report{Identity: "u1", Format: "ext4", CapacityBytes: 100},
		},
		{
			name: "the only partition holds the filesystem", diskStatus: 2, partFacts: "UUID=u2\nLABEL=P\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n/dev/sda1 part\n", rotational: "1", size: "100",
			want: report{Identity: "u2", Format: "ext4", Label: "P", Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a partition table does not hide the only partition", diskFacts: "PTTYPE=gpt\n", partFacts: "UUID=u2\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n/dev/sda1 part\n", rotational: "1", size: "100",
			want: report{Identity: "u2", Format: "ext4", Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "two partitions have no identity", diskFacts: "PTTYPE=gpt\n", partFacts: "UUID=u2\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n/dev/sda1 part\n/dev/sda2 part\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a blank disk", diskStatus: 2, layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a pool member disk", diskFacts: "UUID=1234\nTYPE=zfs_member\nUSAGE=raid\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a RAID member partition", diskStatus: 2, partFacts: "UUID=1234\nTYPE=linux_raid_member\nUSAGE=raid\n", layout: "/dev/sda disk\n/dev/sda1 part\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "swap", diskFacts: "UUID=1234\nTYPE=swap\nUSAGE=other\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "LUKS", diskFacts: "UUID=1234\nTYPE=crypto_LUKS\nUSAGE=crypto\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a filesystem without a UUID", diskFacts: "TYPE=vfat\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a quote and a backslash in the label", diskFacts: "UUID=u1\nLABEL=a\\\"b\\\\c\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Identity: "u1", Format: "ext4", Label: `a"b\c`, Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "two conflicting signatures", diskStatus: 8, partFacts: "UUID=u2\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n/dev/sda1 part\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a stale filesystem under a partition table", diskFacts: "UUID=old\nTYPE=ext4\nUSAGE=filesystem\nPTTYPE=dos\n", partFacts: "UUID=u2\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n/dev/sda1 part\n", rotational: "1", size: "100",
			want: report{Identity: "u2", Format: "ext4", Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a stale filesystem under two partitions", diskFacts: "UUID=old\nTYPE=ext4\nUSAGE=filesystem\nPTTYPE=dos\n", layout: "/dev/sda disk\n/dev/sda1 part\n/dev/sda2 part\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a bcache backing device", diskFacts: "UUID=1234\nTYPE=bcache\nUSAGE=other\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Type: "HDD", CapacityBytes: 100},
		},
		{
			name: "a non-ASCII label", diskFacts: "UUID=u1\nLABEL=归档盘 01\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", rotational: "1", size: "100",
			want: report{Identity: "u1", Format: "ext4", Label: "归档盘 01", Type: "HDD", CapacityBytes: 100},
		},
		{name: "no signature on a disk that cannot be read", diskStatus: 2, layout: "/dev/sda disk\n", size: "100", unreadable: true, wantErr: true},
		{name: "blkid fails on the disk", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", diskStatus: 4, layout: "/dev/sda disk\n", size: "100", wantErr: true},
		{name: "blkid is not installed", diskStatus: 127, layout: "/dev/sda disk\n", size: "100", wantErr: true},
		{name: "the size is unreadable", diskFacts: "UUID=u1\nTYPE=ext4\nUSAGE=filesystem\n", layout: "/dev/sda disk\n", size: "", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			disk, part := h.disk, filepath.Join(h.root, "dev", "sda1")
			require.NoError(t, os.WriteFile(part, nil, 0o644))
			if test.unreadable {
				require.NoError(t, os.Remove(disk))
				require.NoError(t, os.Mkdir(disk, 0o755))
			}
			// Facts are keyed by the device blkid is asked about.
			diskOut, partOut := filepath.Join(h.root, "blkid.disk"), filepath.Join(h.root, "blkid.part")
			require.NoError(t, os.WriteFile(diskOut, []byte(test.diskFacts), 0o644))
			require.NoError(t, os.WriteFile(partOut, []byte(test.partFacts), 0o644))
			h.stub("blkid", fmt.Sprintf("case \"$*\" in\n*%s) cat %s; exit %d ;;\n*) cat %s; exit %d ;;\nesac",
				disk, strconv.Quote(diskOut), test.diskStatus, strconv.Quote(partOut), test.partStatus))
			layout := strings.NewReplacer("/dev/sda1", part, "/dev/sda", disk).Replace(test.layout)
			layoutFile := filepath.Join(h.root, "layout")
			require.NoError(t, os.WriteFile(layoutFile, []byte(layout), 0o644))
			h.stub("lsblk", fmt.Sprintf("case \"$*\" in\n*SERIAL*) printf '%%s' %s ;;\n*) cat %s ;;\nesac", strconv.Quote(test.serial), strconv.Quote(layoutFile)))
			if test.size == "" {
				h.stub("blockdev", "exit 1")
			} else {
				h.echoStub("blockdev", test.size+"\n", 0)
			}
			if test.zoned != "" {
				h.sysfs("zoned", test.zoned)
			}
			if test.rotational != "" {
				h.sysfs("rotational", test.rotational)
			}

			if test.model != "" {
				modelFile := filepath.Join(h.root, "sys", "block", "sda", "device", "model")
				require.NoError(t, os.MkdirAll(filepath.Dir(modelFile), 0o755))
				require.NoError(t, os.WriteFile(modelFile, []byte(test.model+"\n"), 0o644))
			}

			out := filepath.Join(h.root, "out.json")
			output, err := h.run("info", "OUT="+out)
			if test.wantErr {
				require.Error(t, err, output)
				return
			}
			require.NoError(t, err, output)
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			var got report
			require.NoError(t, json.Unmarshal(data, &got), string(data))
			require.Equal(t, test.want, got)
			require.False(t, h.called("mount"))
			require.Contains(t, h.lines()[0], "blkid -p -d -o export")
		})
	}
}

func TestBundledVolumeMountScriptMountsAndVerifies(t *testing.T) {
	for _, test := range []struct {
		name        string
		diskType    string // the filesystem type blkid reports for the disk; empty for no signature
		pttype      bool   // the disk also carries a partition table
		layout      string
		mountedDev  string
		mountedFS   string
		options     string
		mountFails  bool
		numberFails bool   // mountpoint -x cannot give the device number
		wantSource  string // "disk" or "part"; empty when nothing is mounted
		wantErr     bool
		wantUmount  bool
	}{
		{name: "the disk holds the filesystem", diskType: "ext4", layout: "/dev/sda disk\n", mountedDev: "/dev/sda", mountedFS: "ext4", options: "rw,nosuid,nodev,noexec", wantSource: "disk"},
		{name: "a source with a subvolume suffix", diskType: "ext4", layout: "/dev/sda disk\n", mountedDev: "/dev/sda[/data]", mountedFS: "ext4", options: "rw,nosuid,nodev,noexec", wantSource: "disk"},
		{name: "the only partition holds the filesystem", layout: "/dev/sda disk\n/dev/sda1 part\n", mountedDev: "/dev/sda1", mountedFS: "ext4", options: "rw,nosuid,nodev,noexec", wantSource: "part"},
		{name: "a stale filesystem under a partition table", diskType: "ext4", pttype: true, layout: "/dev/sda disk\n/dev/sda1 part\n", mountedDev: "/dev/sda1", mountedFS: "ext4", options: "rw,nosuid,nodev,noexec", wantSource: "part"},
		{name: "two partitions", layout: "/dev/sda disk\n/dev/sda1 part\n/dev/sda2 part\n", wantErr: true},
		{name: "no filesystem", layout: "/dev/sda disk\n", wantErr: true},
		{name: "the device number is unknown", diskType: "ext4", layout: "/dev/sda disk\n", numberFails: true, wantErr: true},
		{name: "another device is mounted", diskType: "ext4", layout: "/dev/sda disk\n", mountedDev: "/dev/sdb", mountedFS: "ext4", options: "rw", wantSource: "disk", wantErr: true, wantUmount: true},
		{name: "another filesystem type", diskType: "ext4", layout: "/dev/sda disk\n", mountedDev: "/dev/sda", mountedFS: "ext3", options: "rw", wantSource: "disk", wantErr: true, wantUmount: true},
		{name: "mounted read-only", diskType: "ext4", layout: "/dev/sda disk\n", mountedDev: "/dev/sda", mountedFS: "ext4", options: "ro,nosuid", wantSource: "disk", wantErr: true, wantUmount: true},
		{name: "nothing is mounted", diskType: "ext4", layout: "/dev/sda disk\n", wantSource: "disk", wantErr: true, wantUmount: true},
		{name: "mount fails", diskType: "ext4", layout: "/dev/sda disk\n", mountFails: true, wantSource: "disk", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			disk, part := h.disk, filepath.Join(h.root, "dev", "sda1")
			point := filepath.Join(h.root, "point")
			facts, status := "", 2
			if test.diskType != "" {
				facts, status = "TYPE="+test.diskType+"\nUSAGE=filesystem\n", 0
			}
			if test.pttype {
				facts += "PTTYPE=gpt\n"
			}
			h.echoStub("blkid", facts, status)
			layout := strings.NewReplacer("/dev/sda1", part, "/dev/sda", disk).Replace(test.layout)
			layoutFile := filepath.Join(h.root, "layout")
			require.NoError(t, os.WriteFile(layoutFile, []byte(layout), 0o644))
			h.stub("lsblk", fmt.Sprintf("cat %s", strconv.Quote(layoutFile)))
			number := fmt.Sprintf("case \"$*\" in\n*%s) echo 8:1 ;;\n*sdb) echo 8:16 ;;\n*/dev/sda) echo 8:0 ;;\n*) exit 1 ;;\nesac", part)
			if test.numberFails {
				number = "exit 1"
			}
			h.stub("mountpoint", number)
			status = 0
			if test.mountFails {
				status = 32
			}
			h.stub("mount", fmt.Sprintf("exit %d", status))
			h.stub("umount", "exit 0")
			mountedSource := strings.NewReplacer("/dev/sda1", part, "/dev/sda", disk, "/dev/sdb", filepath.Join(h.root, "dev", "sdb")).Replace(test.mountedDev)
			h.stub("findmnt", fmt.Sprintf("case \"$*\" in\n*SOURCE*) echo '%s' ;;\n*FSTYPE*) echo %s ;;\n*OPTIONS*) echo %s ;;\nesac", mountedSource, test.mountedFS, test.options))

			output, err := h.run("mount", "MOUNT_POINT="+point, "MEDIA_FORMAT=ext4")
			if test.wantErr {
				require.Error(t, err, output)
			} else {
				require.NoError(t, err, output)
			}
			require.Equal(t, test.wantUmount, h.called("umount"))
			if test.wantSource == "" {
				require.False(t, h.called("mount"))
				return
			}
			source := disk
			if test.wantSource == "part" {
				source = part
			}
			require.Contains(t, h.lines(), fmt.Sprintf("mount -t ext4 -o rw,nodev,nosuid,noexec %s %s", source, point))
			if test.wantUmount {
				require.Contains(t, h.lines(), "umount "+point)
			}
		})
	}
}

func TestBundledVolumeUmountScriptUnmountsOnlyAMountedPoint(t *testing.T) {
	for _, test := range []struct {
		name        string
		mounts      int // mounts stacked at the point
		umountFails bool
		wantErr     bool
		wantUmounts int
	}{
		{name: "a mounted point", mounts: 1, wantUmounts: 1},
		{name: "stacked mounts all come off", mounts: 3, wantUmounts: 3},
		{name: "a point that is not mounted is unmounted already"},
		{name: "the unmount fails", mounts: 1, umountFails: true, wantErr: true, wantUmounts: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			point := filepath.Join(h.root, "point")
			state := filepath.Join(h.root, "mounts")
			require.NoError(t, os.WriteFile(state, []byte(strconv.Itoa(test.mounts)), 0o644))
			h.stub("findmnt", fmt.Sprintf("[ \"$(cat %s)\" -gt 0 ]", strconv.Quote(state)))
			h.stub("sync", "exit 0")
			umount := fmt.Sprintf("echo $(($(cat %[1]s) - 1)) > %[1]s", strconv.Quote(state))
			if test.umountFails {
				umount = "exit 32"
			}
			h.stub("umount", umount)

			output, err := h.run("umount", "MOUNT_POINT="+point)
			if test.wantErr {
				require.Error(t, err, output)
			} else {
				require.NoError(t, err, output)
			}

			// Only this filesystem is flushed, once, before the first unmount.
			var calls []string
			for _, line := range h.lines() {
				if strings.HasPrefix(line, "sync") || strings.HasPrefix(line, "umount") {
					calls = append(calls, line)
				}
			}
			var want []string
			if test.wantUmounts > 0 {
				want = append(want, "sync -f "+point)
			}
			for i := 0; i < test.wantUmounts; i++ {
				want = append(want, "umount "+point)
			}
			require.Equal(t, want, calls)
		})
	}
}

// blockDevice makes the host's disk a block device node with its sysfs entry, which only root can do.
func (h *volumeScriptHost) blockDevice(sysfsDevice bool) {
	h.t.Helper()
	require.NoError(h.t, os.Remove(h.disk))
	if err := syscall.Mknod(h.disk, syscall.S_IFBLK|0o600, 8<<8); err != nil {
		h.t.Skipf("cannot create a block device node: %v", err)
	}
	if sysfsDevice {
		require.NoError(h.t, os.MkdirAll(filepath.Join(h.root, "sys", "block", "sda", "device"), 0o755))
	}
}

func TestBundledVolumeFormatScriptWipesAndMakesOneFilesystem(t *testing.T) {
	for _, test := range []struct {
		name      string
		label     string
		wipeFails bool
		mkfsFails bool
		wantMkfs  string
		wantErr   bool
	}{
		{name: "a label", label: "Photos", wantMkfs: "mkfs.ext4 -F -m 0 -L Photos %s"},
		{name: "no label", wantMkfs: "mkfs.ext4 -F -m 0 %s"},
		{name: "a long label is cut to 16 bytes", label: "Family Photos 2024 and 2025", wantMkfs: "mkfs.ext4 -F -m 0 -L Family Photos 20 %s"},
		{name: "a label is cut at a character boundary", label: "归档盘归档盘归档盘", wantMkfs: "mkfs.ext4 -F -m 0 -L 归档盘归档 %s"},
		{name: "a short non-ASCII label is kept", label: "归档盘", wantMkfs: "mkfs.ext4 -F -m 0 -L 归档盘 %s"},
		{name: "wipefs fails", wipeFails: true, wantErr: true},
		{name: "mkfs fails", mkfsFails: true, wantErr: true, wantMkfs: "mkfs.ext4 -F -m 0 %s"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			h.blockDevice(true)
			wipe := "exit 0"
			if test.wipeFails {
				wipe = "exit 1"
			}
			mkfs := "exit 0"
			if test.mkfsFails {
				mkfs = "exit 1"
			}
			h.stub("wipefs", wipe)
			h.stub("blockdev", "exit 1")
			h.stub("mkfs.ext4", mkfs)
			h.stub("mount", "exit 1")

			output, err := h.run("format", "MEDIA_NAME="+test.label)
			if test.wantErr {
				require.Error(t, err, output)
			} else {
				require.NoError(t, err, output)
			}

			// The link is resolved once: wipefs runs without --force and mkfs follows on the same disk.
			lines := h.lines()
			require.Equal(t, "wipefs --all "+h.disk, lines[0])
			require.False(t, h.called("mount"))
			require.False(t, h.called("blockdev"))
			if test.wantMkfs == "" {
				require.False(t, h.called("mkfs.ext4"))
				return
			}
			require.Equal(t, fmt.Sprintf(test.wantMkfs, h.disk), lines[len(lines)-1])
		})
	}
}

func TestBundledVolumeFormatScriptRefusesWhatIsNotAWholeDisk(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(h *volumeScriptHost)
	}{
		{name: "a path that is not a block device", setup: func(h *volumeScriptHost) {
			require.NoError(t, os.MkdirAll(filepath.Join(h.root, "sys", "block", "sda", "device"), 0o755))
		}},
		{name: "a block device without a physical device in sysfs", setup: func(h *volumeScriptHost) { h.blockDevice(false) }},
		{name: "a host-managed zoned disk", setup: func(h *volumeScriptHost) {
			h.blockDevice(true)
			h.sysfs("zoned", "host-managed")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			test.setup(h)
			h.stub("wipefs", "exit 0")
			h.stub("mkfs.ext4", "exit 0")

			output, err := h.run("format", "MEDIA_NAME=x")
			require.Error(t, err, output)
			require.Empty(t, h.lines(), "nothing is wiped or made")
		})
	}
}

func TestBundledZonedVolumeFormatScriptWipesAndMakesOneFilesystem(t *testing.T) {
	for _, test := range []struct {
		name      string
		label     string
		wipeFails bool
		mkfsFails bool
		wantMkfs  string
		wantErr   bool
	}{
		{name: "a label", label: "Photos", wantMkfs: "mkfs.btrfs -f -O zoned -L Photos %s"},
		{name: "no label", wantMkfs: "mkfs.btrfs -f -O zoned %s"},
		{name: "a long label is cut to 255 bytes", label: strings.Repeat("a", 300), wantMkfs: "mkfs.btrfs -f -O zoned -L " + strings.Repeat("a", 255) + " %s"},
		{name: "a label is cut at a character boundary", label: "a" + strings.Repeat("归", 100), wantMkfs: "mkfs.btrfs -f -O zoned -L a" + strings.Repeat("归", 84) + " %s"},
		{name: "wipefs fails", wipeFails: true, wantErr: true},
		{name: "mkfs fails", mkfsFails: true, wantErr: true, wantMkfs: "mkfs.btrfs -f -O zoned %s"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			h.blockDevice(true)
			h.sysfs("zoned", "host-managed")
			wipe := "exit 0"
			if test.wipeFails {
				wipe = "exit 1"
			}
			mkfs := "exit 0"
			if test.mkfsFails {
				mkfs = "exit 1"
			}
			h.stub("wipefs", wipe)
			h.stub("mkfs.btrfs", mkfs)
			h.stub("mkfs.ext4", "exit 0")
			h.stub("mount", "exit 1")

			output, err := h.run("format.btrfs-zoned", "MEDIA_NAME="+test.label)
			if test.wantErr {
				require.Error(t, err, output)
			} else {
				require.NoError(t, err, output)
			}

			lines := h.lines()
			require.Equal(t, "wipefs --all "+h.disk, lines[0])
			require.False(t, h.called("mount"))
			require.False(t, h.called("mkfs.ext4"))
			if test.wantMkfs == "" {
				require.False(t, h.called("mkfs.btrfs"))
				return
			}
			require.Equal(t, fmt.Sprintf(test.wantMkfs, h.disk), lines[len(lines)-1])
		})
	}
}

func TestBundledZonedVolumeFormatScriptRefusesWhatIsNotAZonedWholeDisk(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(h *volumeScriptHost)
	}{
		{name: "a path that is not a block device", setup: func(h *volumeScriptHost) {
			require.NoError(t, os.MkdirAll(filepath.Join(h.root, "sys", "block", "sda", "device"), 0o755))
			h.sysfs("zoned", "host-managed")
		}},
		{name: "a block device without a physical device in sysfs", setup: func(h *volumeScriptHost) {
			h.blockDevice(false)
			h.sysfs("zoned", "host-managed")
		}},
		{name: "a conventional disk", setup: func(h *volumeScriptHost) {
			h.blockDevice(true)
			h.sysfs("zoned", "none")
		}},
		{name: "a disk that reports no zoned model", setup: func(h *volumeScriptHost) { h.blockDevice(true) }},
		{name: "a host-aware disk", setup: func(h *volumeScriptHost) {
			h.blockDevice(true)
			h.sysfs("zoned", "host-aware")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newVolumeScriptHost(t)
			test.setup(h)
			h.stub("wipefs", "exit 0")
			h.stub("mkfs.btrfs", "exit 0")

			output, err := h.run("format.btrfs-zoned", "MEDIA_NAME=x")
			require.Error(t, err, output)
			require.Empty(t, h.lines(), "nothing is wiped or made")
		})
	}
}
