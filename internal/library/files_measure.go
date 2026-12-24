package library

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/samuelncui/yatm/entity"
)

// DirectoryContent is what all regular Files below a Library directory add up to, at any depth.
type DirectoryContent struct {
	ParentID int64
	Bytes    int64
	// Unknown counts the Files without a recorded size.
	Unknown int64
}

// MeasureDirectories returns the content of a Library directory and of every directory below it, by ID.
func (l *Library) MeasureDirectories(ctx context.Context, directory int64) (map[int64]*DirectoryContent, error) {
	const below = `WITH RECURSIVE below(id, parent_id) AS (
		SELECT id, parent_id FROM files WHERE parent_id = @directory AND kind = @kind
		UNION SELECT files.id, files.parent_id FROM files JOIN below ON files.parent_id = below.id WHERE files.kind = @kind
	) `
	names := map[string]any{"directory": directory, "kind": entity.FileKind_FILE_KIND_DIRECTORY, "regular": entity.FileKind_FILE_KIND_REGULAR}
	db := l.readDB().WithContext(ctx)
	contents := map[int64]*DirectoryContent{directory: {}}
	var directories []struct{ ID, ParentID int64 }
	if err := db.Raw(below+"SELECT id, parent_id FROM below", names).Scan(&directories).Error; err != nil {
		return nil, fmt.Errorf("list directories to measure failed, id=%d, %w", directory, err)
	}
	for _, row := range directories {
		contents[row.ID] = &DirectoryContent{ParentID: row.ParentID}
	}

	// The database adds up the Files of each directory, and every directory above it takes the sum.
	var sums []struct{ ParentID, Bytes, Unknown int64 }
	if err := db.Raw(below+`SELECT parent_id, COALESCE(SUM(size), 0) AS bytes, COUNT(*) - COUNT(size) AS unknown FROM (
		SELECT files.parent_id, `+fileFact("size", "original.size")+` AS size
		FROM (SELECT id FROM below UNION ALL SELECT @directory) AS measured JOIN files ON files.parent_id = measured.id
		LEFT JOIN file_locations AS original ON original.file_id = files.id WHERE files.kind = @regular
	) AS sizes GROUP BY parent_id`, names).Scan(&sums).Error; err != nil {
		return nil, fmt.Errorf("measure Library directories failed, id=%d, %w", directory, err)
	}
	for _, sum := range sums {
		for id, content := sum.ParentID, contents[sum.ParentID]; content != nil; id, content = content.ParentID, contents[content.ParentID] {
			content.Bytes += sum.Bytes
			content.Unknown += sum.Unknown
			if id == directory {
				break
			}
		}
	}
	return contents, nil
}

// ReadLocationBoundaries loads only registrations overlapping this measurement's root.
func (l *Library) ReadLocationBoundaries(ctx context.Context, location *Location) ([]string, error) {
	// Ancestors are a depth-bounded exact set; descendants use an escaped prefix query. Both sides are
	// lowered by the database, so the match ignores letter case on every dialect.
	ancestors := []string{location.RootPath}
	for parent := filepath.Dir(location.RootPath); ; parent = filepath.Dir(parent) {
		ancestors = append(ancestors, parent)
		if parent == filepath.Dir(parent) {
			break
		}
	}
	prefix := strings.TrimRight(location.RootPath, string(filepath.Separator)) + string(filepath.Separator)
	var roots []string
	err := l.readDB().WithContext(ctx).Model(&Location{}).
		Where("executor_id = ? AND id <> ?", location.ExecutorID, location.ID).
		Where(fmt.Sprintf("root_path IN ? OR LOWER(root_path) LIKE LOWER(?) ESCAPE '%c'", likeEscape), ancestors,
			escapeLike(prefix, false)+"%").
		Pluck("root_path", &roots).Error
	return roots, err
}
