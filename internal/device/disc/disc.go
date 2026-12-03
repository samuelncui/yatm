// Package disc holds what a burn writes: the filesystem UUID and the label.
package disc

import (
	"fmt"
	"unicode"
)

// LabelLimit is the longest ISO 9660 volume label in bytes.
const LabelLimit = 32

// ValidateLabel checks that a name is usable as an ISO 9660 volume label, which a Disc's name is: at
// most LabelLimit bytes and no control characters.
func ValidateLabel(name string) error {
	if len(name) > LabelLimit {
		return fmt.Errorf("a Disc name is its volume label and takes at most %d bytes, got %d", LabelLimit, len(name))
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("a Disc name is its volume label and takes no control characters")
		}
	}
	return nil
}
