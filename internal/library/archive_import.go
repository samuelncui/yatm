package library

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// countNewImportDirectories counts the logical parent directories an import to logicalPath would create.
func countNewImportDirectories(tx *gorm.DB, logicalPath string) (int64, error) {
	// Follow the same kind-aware collision names that actual admission creates or reuses.
	parts := strings.Split(logicalPath, "/")
	parentID := int64(0)
	for index, name := range parts {
		if !utf8.ValidString(name) {
			return 0, fmt.Errorf("imported original component is not valid UTF-8")
		}
		directory := index < len(parts)-1
		kind := entity.FileKind_FILE_KIND_REGULAR
		if directory {
			kind = entity.FileKind_FILE_KIND_DIRECTORY
		}
		var existing *fileRow
		if _, err := entity.ResolveName(name, func(candidate string) (bool, error) {
			stored, err := storedChild(tx, parentID, candidate)
			if err != nil || stored == nil {
				return false, err
			}
			if directory && stored.Kind == kind {
				existing = stored
				return false, nil
			}
			return true, nil
		}); err != nil {
			return 0, err
		}

		// Nothing exists below a missing name, so every remaining directory is new.
		if existing == nil {
			return int64(len(parts) - 1 - index), nil
		}
		parentID = existing.ID
	}
	return 0, nil
}
