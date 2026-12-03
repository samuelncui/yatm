package disk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// sectorSize is the unit of /sys/block/<name>/size, whatever the disk's logical sector size.
const sectorSize = 512

// lister reads udev state through lsblk, sysfs and the mount table. The paths are fields so tests can
// point them at fixtures.
type lister struct {
	lsblk     func(ctx context.Context) ([]byte, error)
	sysBlock  string
	mountinfo string
	byID      string
	devDir    string
}

func lsblkOutput(ctx context.Context) ([]byte, error) {
	out, err := exec.CommandContext(ctx, "lsblk", "--json", "--output", "NAME,TYPE,FSTYPE,MAJ:MIN").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("run lsblk failed, %w: %s", err, bytes.TrimSpace(exitErr.Stderr))
		}
		return nil, fmt.Errorf("run lsblk failed, %w", err)
	}
	return out, nil
}

type lsblkOutputJSON struct {
	BlockDevices []lsblkNode `json:"blockdevices"`
}

type lsblkNode struct {
	Name     string      `json:"name"`
	Type     string      `json:"type"`
	FSType   string      `json:"fstype"`
	MajMin   string      `json:"maj:min"`
	Children []lsblkNode `json:"children"`
}

// listed is a listed disk with its kernel name.
type listed struct {
	Disk
	name string
}

// List reads lsblk, sysfs and the mount table only; it never opens a disk.
func (l *lister) List(ctx context.Context) ([]Disk, error) {
	found, _, err := l.scan(ctx)
	if err != nil {
		return nil, err
	}

	disks := make([]Disk, 0, len(found))
	for _, item := range found {
		disks = append(disks, item.Disk)
	}
	return disks, nil
}

// Signatures runs wipefs and lsblk on the disk.
func (l *lister) Signatures(ctx context.Context, device string) ([]Signature, error) {
	return ListSignatures(ctx, device)
}

// Check re-reads one disk. It opens a disk that looks usable exclusively once, the only place a disk
// is opened for exclusive use (Signatures reads it with wipefs), so the caller holds the disk's lease.
func (l *lister) Check(ctx context.Context, device string) (Disk, error) {
	found, canonical, err := l.scan(ctx)
	if err != nil {
		return Disk{}, err
	}

	canon, ok := canonical[device]
	if !ok {
		return Disk{}, fmt.Errorf("check %s failed, %w", device, ErrNotFound)
	}
	for _, item := range found {
		if item.Device != canon {
			continue
		}

		// The kernel refuses an exclusive open of a disk that something else holds.
		if item.State == Usable {
			if err := exclusiveOpen(filepath.Join(l.devDir, item.name)); err != nil {
				item.State, item.Detail = Claimed, "cannot be opened exclusively: "+err.Error()
			}
		}
		return item.Disk, nil
	}
	return Disk{}, fmt.Errorf("check %s failed, %w", device, ErrNotFound)
}

// scan returns the listable disks and maps every by-id link of a listed disk to its Device.
func (l *lister) scan(ctx context.Context) ([]listed, map[string]string, error) {
	// Read the three sources of state: lsblk, the by-id links and the mount table.
	out, err := l.lsblk(ctx)
	if err != nil {
		return nil, nil, err
	}
	var tree lsblkOutputJSON
	if err := json.Unmarshal(out, &tree); err != nil {
		return nil, nil, fmt.Errorf("parse lsblk output failed, %w", err)
	}

	links, err := readByID(l.byID)
	if err != nil {
		return nil, nil, err
	}
	mounts, err := readMountinfo(l.mountinfo)
	if err != nil {
		return nil, nil, err
	}

	// Describe each listable disk, skipping one that was unplugged since lsblk ran.
	var disks []listed
	canonical := make(map[string]string)
	for _, node := range tree.BlockDevices {
		names := links[node.Name]
		if len(names) == 0 || !l.listable(node) {
			continue
		}

		capacity, err := l.capacity(node.Name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}

		device := filepath.Join(l.byID, names[0])
		state, detail, where := classify(node, mounts)
		disks = append(disks, listed{Disk: Disk{Device: device, CapacityBytes: capacity, State: state, Detail: detail, MountPoints: where}, name: node.Name})
		for _, name := range names {
			canonical[filepath.Join(l.byID, name)] = device
		}
	}

	sort.Slice(disks, func(i, j int) bool { return disks[i].Device < disks[j].Device })
	return disks, canonical, nil
}

// listable is a physical whole disk none of whose signatures marks a storage pool, RAID or LVM member.
func (l *lister) listable(node lsblkNode) bool {
	if node.Type != "disk" {
		return false
	}
	if _, err := os.Stat(filepath.Join(l.sysBlock, node.Name, "device")); err != nil {
		return false
	}
	return !hasMember(node)
}

func hasMember(node lsblkNode) bool {
	if strings.HasSuffix(node.FSType, "_member") {
		return true
	}
	for _, child := range node.Children {
		if child.Type == "part" && hasMember(child) {
			return true
		}
	}
	return false
}

func (l *lister) capacity(name string) (uint64, error) {
	raw, err := os.ReadFile(filepath.Join(l.sysBlock, name, "size"))
	if err != nil {
		return 0, fmt.Errorf("read the size of %s failed, %w", name, err)
	}
	sectors, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse the size of %s failed, %w", name, err)
	}
	return sectors * sectorSize, nil
}

// classify checks the mount table first, then holders.
func classify(node lsblkNode, mounts map[string][]string) (State, string, []string) {
	var where []string
	var holders []string
	collect(node, mounts, &where, &holders)

	if len(where) > 0 {
		return MountedElsewhere, "mounted at " + strings.Join(where, ", "), where
	}
	if len(holders) > 0 {
		return Claimed, "held by " + strings.Join(holders, ", "), nil
	}
	return Usable, "", nil
}

// collect gathers where the disk and its partitions are mounted, and the non-partition children, which
// are holders.
func collect(node lsblkNode, mounts map[string][]string, where, holders *[]string) {
	for _, key := range []string{node.MajMin, "/dev/" + node.Name} {
		for _, point := range mounts[key] {
			if !slices.Contains(*where, point) {
				*where = append(*where, point)
			}
		}
	}
	for _, child := range node.Children {
		if child.Type != "part" {
			*holders = append(*holders, child.Name)
			continue
		}
		collect(child, mounts, where, holders)
	}
}

// exclusiveOpen opens the device read-only with O_EXCL, which a block device refuses while it is
// mounted or held, and reads nothing. Opening a removable disk can still make the kernel probe it.
func exclusiveOpen(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_EXCL, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// readByID maps each kernel device name to its by-id links, sorted; the first is the name that Device
// uses. A partition's links sit under the partition's own name, so they never match a disk. Rather than rank link families, the lowest name wins, except that
// wwn and eui links, which many disks share with a more readable one, come last.
func readByID(dir string) (map[string][]string, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s failed, %w", dir, err)
	}

	// Group the links by the kernel name they point to.
	links := make(map[string][]string)
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		name := filepath.Base(target)
		links[name] = append(links[name], entry.Name())
	}

	// Order each group so that the readable link is first and the shared opaque ones are last.
	for _, names := range links {
		sort.Slice(names, func(i, j int) bool {
			if a, b := opaque(names[i]), opaque(names[j]); a != b {
				return b
			}
			return names[i] < names[j]
		})
	}
	return links, nil
}

func opaque(link string) bool {
	return strings.HasPrefix(link, "wwn-") || strings.HasPrefix(link, "nvme-eui.") || strings.HasPrefix(link, "nvme-uuid.")
}

// readMountinfo maps a device's MAJ:MIN and its source path, as written and with symlinks resolved, to
// the mount points of its filesystems.
func readMountinfo(path string) (map[string][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the mount table failed, %w", err)
	}

	// Index each filesystem by its device number and its source path.
	mounts := make(map[string][]string)
	for _, line := range bytes.Split(raw, []byte("\n")) {
		// id parent major:minor root mount-point options [optional...] - fstype source super-options
		fields := strings.Fields(string(line))
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+3 {
			continue
		}

		// A btrfs mount reports an anonymous MAJ:MIN, so the source path identifies it too, possibly
		// through a link such as /dev/disk/by-uuid/....
		point := unescapeMountinfo(fields[4])
		mounts[fields[2]] = append(mounts[fields[2]], point)
		source := fields[sep+2]
		if !strings.HasPrefix(source, "/") {
			continue
		}
		mounts[source] = append(mounts[source], point)
		if resolved, err := filepath.EvalSymlinks(source); err == nil && resolved != source {
			mounts[resolved] = append(mounts[resolved], point)
		}
	}
	return mounts, nil
}

// unescapeMountinfo decodes the \040-style octal escapes the kernel writes for spaces and the like.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}

	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
