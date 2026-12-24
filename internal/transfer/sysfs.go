package transfer

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// linuxSystem groups Linux paths through sysfs and the mount table. The fields are paths so tests can
// point them at fixtures; this logic builds on every operating system.
type linuxSystem struct {
	sysRoot   string // normally /sys
	mountinfo string // normally /proc/self/mountinfo
}

// group returns the disk group of realPath, a path with symlinks resolved on the device major:minor. A
// device that resolves to whole disks groups by them; an anonymous device (major 0), such as ZFS, btrfs,
// NFS, FUSE or tmpfs, or one that does not resolve, is one group per mount point.
func (l linuxSystem) group(realPath string, major, minor uint32) (Group, error) {
	// Resolve a disk-backed device to its whole disks.
	reason := "not on a single disk"
	if major != 0 {
		name, disks, err := l.wholeDisks(major, minor)
		if err == nil {
			return diskGroup(name, disks), nil
		}
		reason = fmt.Sprintf("device %d:%d not resolved in sysfs: %v", major, minor, err)
	}

	// Fall back to the mount point that contains the path.
	m, err := l.mountOf(realPath)
	if err != nil {
		return Group{}, err
	}
	return mountGroup(m.point, m.fstype, m.source, reason), nil
}

// wholeDisks returns the kernel name of the device major:minor and the sorted names of the whole disks
// under it.
func (l linuxSystem) wholeDisks(major, minor uint32) (string, []string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Join(l.sysRoot, "dev", "block", fmt.Sprintf("%d:%d", major, minor)))
	if err != nil {
		return "", nil, err
	}
	found := make(map[string]struct{})
	if err := collectDisks(dir, found); err != nil {
		return "", nil, err
	}
	return filepath.Base(dir), slices.Sorted(maps.Keys(found)), nil
}

// collectDisks adds the whole disks under the sysfs device directory dir. A partition's directory sits
// inside its disk's; a device-mapper device (LUKS, LVM) or md RAID lists the devices it is built on under
// slaves, followed recursively; a device with neither is a whole disk.
func collectDisks(dir string, found map[string]struct{}) error {
	if _, err := os.Stat(filepath.Join(dir, "partition")); err == nil {
		return collectDisks(filepath.Dir(dir), found)
	}

	// A whole disk has an empty or no slaves directory.
	slaves, _ := os.ReadDir(filepath.Join(dir, "slaves"))
	if len(slaves) == 0 {
		found[filepath.Base(dir)] = struct{}{}
		return nil
	}
	for _, slave := range slaves {
		target, err := filepath.EvalSymlinks(filepath.Join(dir, "slaves", slave.Name()))
		if err != nil {
			return err
		}
		if err := collectDisks(target, found); err != nil {
			return err
		}
	}
	return nil
}

// diskGroup is the group of the whole disks under the device name.
func diskGroup(name string, disks []string) Group {
	label := "disk " + disks[0]
	if len(disks) > 1 {
		label = "disks " + strings.Join(disks, ", ")
	}
	if len(disks) > 1 || disks[0] != name {
		label += " (via " + name + ")"
	}
	return Group{Key: "disk:" + strings.Join(disks, ","), Description: label}
}

// mount is the part of a mount table line that grouping reads.
type mount struct {
	point, fstype, source string
}

// mountOf returns the mount that contains realPath: the longest mount point that is a prefix of it, the
// later line when one mount covers another at the same point.
func (l linuxSystem) mountOf(realPath string) (mount, error) {
	raw, err := os.ReadFile(l.mountinfo)
	if err != nil {
		return mount{}, fmt.Errorf("read the mount table failed, %w", err)
	}

	var found mount
	for _, line := range strings.Split(string(raw), "\n") {
		// id parent major:minor root mount-point options [optional...] - fstype source super-options
		fields := strings.Fields(line)
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+3 {
			continue
		}
		point := unescapeMountinfo(fields[4])
		if !within(realPath, point) || len(point) < len(found.point) {
			continue
		}
		found = mount{point: point, fstype: fields[sep+1], source: unescapeMountinfo(fields[sep+2])}
	}
	if found.point == "" {
		return mount{}, fmt.Errorf("no mount point contains %s", realPath)
	}
	return found, nil
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	return dir == "/" || path == dir || strings.HasPrefix(path, dir+"/")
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
