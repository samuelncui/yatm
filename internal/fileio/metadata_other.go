//go:build !darwin && !linux

package fileio

import (
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/samuelncui/yatm/internal/fileio/signature"
)

// ReadAttributes captures nothing on platforms without native metadata support.
func ReadAttributes(string, fs.FileInfo, bool) (Attributes, error) {
	return Attributes{}, nil
}

// SetMetadata applies the permissions and timestamp; attributes and ownership are not restored here, and so neither
// is a setuid or setgid bit, with which the file would run as whoever it belongs to now.
func SetMetadata(name string, mode fs.FileMode, modTime time.Time, _ Attributes) error {
	if err := os.Chmod(name, mode&^(fs.ModeSetuid|fs.ModeSetgid)); err != nil {
		return fmt.Errorf("chmod fail, %w", err)
	}
	if err := os.Chtimes(name, modTime, modTime); err != nil {
		return fmt.Errorf("chtimes fail, %w", err)
	}
	return nil
}

// Preallocate reserves size bytes for a random output.
func Preallocate(file *os.File, size int64) error {
	return file.Truncate(size)
}

// OrdinaryXattr reports whether an extended attribute is copied with a file; the managed signature
// entry never is.
func OrdinaryXattr(name string) bool {
	return !signature.IsAttribute(name)
}
