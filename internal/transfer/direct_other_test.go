//go:build !linux

package transfer

import "os"

// openDirect opens path normally and reports false: the benchmark bypasses the page cache only on Linux.
func openDirect(path string, flag int) (*os.File, bool, error) {
	file, err := os.OpenFile(path, flag, 0o644)
	return file, false, err
}
