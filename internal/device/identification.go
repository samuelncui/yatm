package device

import (
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/disk"
)

// Identification is what a kind's identification script reported about the medium in a device. An
// attempt identifies its medium once and its Session uses that result. Identity is the match key and
// is empty when nothing identifiable is there (an unassigned Tape); the other facts are shown, never
// matched, and zero means not reported.
type Identification struct {
	Identity     string
	Type         string
	SerialNumber string
	// Name is the name a new record takes when the user gives none, as the identification script
	// suggested it; empty when it suggested none, which keeps the kind's own default (DefaultName).
	Name            string
	Label           string
	Format          string
	SequentialWrite bool
	CapacityBytes   int64
	// Blank reports a disc that has never been written; a Disc's script reports it.
	Blank bool
	// Disk is a Hard disk's check under its lease, made right before it was identified; nil for other kinds.
	// It stays here because the Identification is the one value an attempt hands from admission to its
	// Session, and the Backend contract carries nothing else.
	Disk *disk.Disk
	// DiskKey is the key the Hard disk was leased under.
	DiskKey string
}

// Capacity is the capacity the identification reported, zero when it reported none.
func (i *Identification) Capacity() int64 { return i.CapacityBytes }

// DefaultName is the name a new record takes when the user gives none: the suggested name, else the identity.
func (i *Identification) DefaultName() string {
	if i.Name != "" {
		return i.Name
	}
	return i.Identity
}

// Describe stores the facts shown, never matched, in profile, which becomes a new record's.
func (i *Identification) Describe(profile *entity.MediaProfile) *entity.MediaProfile {
	profile.Type, profile.SerialNumber, profile.Label = i.Type, i.SerialNumber, i.Label
	return profile
}
