//go:build unix && !linux && !darwin

package transfer

import "fmt"

// NewGrouper returns a Grouper with one group per filesystem device, since this operating system has no
// disk grouping.
func NewGrouper() *Grouper {
	return newGrouper(statDevice, func(_ string, dev uint64) (Group, error) {
		return Group{
			Key:         fmt.Sprintf("dev:%d", dev),
			Description: fmt.Sprintf("filesystem device %d (no disk grouping on this operating system; one group per filesystem)", dev),
		}, nil
	})
}
