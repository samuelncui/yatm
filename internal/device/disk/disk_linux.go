//go:build linux

package disk

// New returns the provider that reads this machine's udev state, sysfs and mount table.
func New() Provider {
	return &lister{
		lsblk:     lsblkOutput,
		sysBlock:  "/sys/block",
		mountinfo: "/proc/self/mountinfo",
		byID:      "/dev/disk/by-id",
		devDir:    "/dev",
	}
}
