//go:build !darwin && !freebsd && !linux

package signature

import (
	"errors"
	"os"
)

// Other platforms store no entry: every read is a miss and every write is unsupported.

func readXattr(*os.File) ([]byte, error) {
	return nil, errors.ErrUnsupported
}

func writeXattr(*os.File, []byte) error {
	return errors.ErrUnsupported
}

func writePathXattr(string, []byte) error {
	return errors.ErrUnsupported
}

func isMissing(error) bool {
	return false
}

func isUnsupported(error) bool {
	return false
}
