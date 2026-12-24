package fileio

import (
	"os"
	"strings"

	"github.com/samuelncui/yatm/internal/fileio/signature"
)

// Preallocate reserves size bytes for a random output.
func Preallocate(file *os.File, size int64) error {
	return file.Truncate(size)
}

// OrdinaryXattr reports whether an extended attribute is copied with a file; neither system
// attributes nor the managed signature entry are.
func OrdinaryXattr(name string) bool {
	return !strings.HasPrefix(name, "system.") && !signature.IsAttribute(name)
}
