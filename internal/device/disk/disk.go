// Package disk lists the attached hard disks a Volume can live on. Listing reads lsblk, sysfs and the
// mount table and sends no I/O to the disks; only Check, called under the disk's lease, opens one, and
// Signatures reads the disk's existing data with wipefs.
package disk

import (
	"context"
	"errors"

	"github.com/samuelncui/yatm/internal/usertext"
)

// State says whether YATM may take a disk for a Job.
type State int

const (
	// Unknown is the zero value: a Disk whose state was not set.
	Unknown State = iota
	// Usable is a disk that is not mounted and has no holders; Check also confirms that it opens
	// exclusively.
	Usable
	// MountedElsewhere is a disk or a partition of it that appears in the mount table.
	MountedElsewhere
	// Claimed is a disk the kernel has given to something else: a holder such as a dm or md child, or,
	// from Check, a failed exclusive open.
	Claimed
)

// Disk is one attached whole disk.
type Disk struct {
	// Device is the disk's stable /dev/disk/by-id link.
	Device        string
	CapacityBytes uint64
	State         State
	// Detail says where the disk is mounted or why it is claimed; it is empty for a usable disk.
	Detail string
	// MountPoints are the mount points of the disk and its partitions, set when State is MountedElsewhere.
	MountPoints []string
}

// ErrNotFound reports a device that is not an attached, listable whole disk.
var ErrNotFound = usertext.With(errors.New("not an attached hard disk"), "This device is not an attached hard disk. Select a disk from the list.")

// Provider finds the hard disks YATM may use.
type Provider interface {
	// List returns the listable disks ordered by Device, without opening any of them.
	List(ctx context.Context) ([]Disk, error)
	// Check re-reads one disk, given any of its /dev/disk/by-id links, and returns ErrNotFound if it is
	// not listable. A disk that looks usable is also opened exclusively once, so call it under the
	// disk's lease right before using the disk.
	Check(ctx context.Context, device string) (Disk, error)
	// Signatures lists, without changing anything, every signature on the disk and its partitions. Call
	// it under the disk's lease.
	Signatures(ctx context.Context, device string) ([]Signature, error)
}
