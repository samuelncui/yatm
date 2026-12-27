package media

import (
	"fmt"

	"github.com/samuelncui/yatm/internal/usertext"
)

// checkIdentity requires the identity a medium reported to be the expected Media's. Every kind matches
// by identity alone, a Tape by its barcode, a Disc and a Volume by their filesystem UUID; an empty
// identity is reported as its own failure.
func checkIdentity(identified, expected string) error {
	if identified == "" {
		return usertext.With(fmt.Errorf("the loaded medium reports no identity, expected=%q", expected), "YATM cannot identify the loaded medium. Load the Media %q.", expected)
	}
	if identified != expected {
		return usertext.With(fmt.Errorf("the loaded medium is not the expected Media, expected=%q loaded=%q", expected, identified), "The loaded medium is %q. This operation needs the Media %q. Load that Media.", identified, expected)
	}
	return nil
}
