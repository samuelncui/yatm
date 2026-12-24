package transfer

import (
	"regexp"
	"strings"
)

// darwinMount holds the statfs fields macOS grouping reads; this logic builds on every operating system.
type darwinMount struct {
	from   string // f_mntfromname, such as /dev/disk3s5
	fstype string // f_fstypename
	on     string // f_mntonname
}

// localDisk matches a local disk source and captures its whole disk, which for APFS is the container.
var localDisk = regexp.MustCompile(`^/dev/(disk[0-9]+)(?:s[0-9]+)*$`)

// darwinGroup groups a local disk source by its whole disk, so the volumes of one APFS container share a
// group. Any other source, such as a network filesystem, macFUSE or devfs, is one group per mount point.
func darwinGroup(m darwinMount) Group {
	match := localDisk.FindStringSubmatch(m.from)
	if match == nil {
		return mountGroup(m.on, m.fstype, m.from, "not on a local disk")
	}

	kind := "disk"
	if m.fstype == "apfs" {
		kind = "APFS container"
	}
	return Group{Key: "disk:" + match[1], Description: kind + " " + match[1] + " (via " + strings.TrimPrefix(m.from, "/dev/") + ")"}
}
