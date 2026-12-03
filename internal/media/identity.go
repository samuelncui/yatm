package media

import "fmt"

// checkIdentity requires the identity a medium reported to be the expected Media's. Every kind matches
// by identity alone, a Tape by its barcode, a Disc and a Volume by their filesystem UUID; an empty
// identity is reported as its own failure.
func checkIdentity(identified, expected string) error {
	if identified == "" {
		return fmt.Errorf("the loaded medium reports no identity, expected=%q", expected)
	}
	if identified != expected {
		return fmt.Errorf("the loaded medium is not the expected Media, expected=%q loaded=%q", expected, identified)
	}
	return nil
}
