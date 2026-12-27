// Package disc holds what a burn writes: the filesystem UUID and the label.
package disc

import (
	"fmt"
	"unicode"

	"github.com/samuelncui/yatm/internal/usertext"
)

// LabelLimit is the longest ISO 9660 volume label in bytes.
const LabelLimit = 32

// ValidateLabel checks that a name is usable as an ISO 9660 volume label, which a Disc's name is: at
// most LabelLimit bytes and no control characters.
func ValidateLabel(name string) error {
	if len(name) > LabelLimit {
		return usertext.With(fmt.Errorf("a Disc name is its volume label and takes at most %d bytes, got %d", LabelLimit, len(name)), "The Disc name is too long. Use a name of at most %d bytes.", LabelLimit)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return usertext.With(fmt.Errorf("a Disc name is its volume label and takes no control characters"), "The Disc name has a control character. Remove it.")
		}
	}
	return nil
}
