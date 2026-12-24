package library

import (
	"context"
	"fmt"
)

// LocationOriginalsPage reads one page of a Location's recorded originals, regardless of current accessibility,
// from the start or after an original of an earlier page, which may be gone meanwhile. Originals of one directory
// stand together, by name. Each row is the association itself; a caller that also needs retained evidence reads
// it separately through ReadFileTrackingKeys.
func (l *Library) LocationOriginalsPage(ctx context.Context, locationID int64, after *FileLocation, limit int) ([]*FileLocation, error) {
	if limit <= 0 || limit > 1000 {
		return nil, fmt.Errorf("invalid original manifest page size")
	}
	var place treeRow
	if after != nil {
		place = after.treeRow()
	}
	return filesAfter[FileLocation](newPathTree(l.readDB().WithContext(ctx), originalTable, locationID), place, limit)
}

// WalkLocationOriginals yields the originals recorded at a path of a Location in bounded pages: the file there
// and everything below the directory there, or all originals for an empty path.
func (l *Library) WalkLocationOriginals(ctx context.Context, locationID int64, path string, yield func([]*FileLocation) error) error {
	if path != "" {
		return walkOriginals(newPathTree(l.readDB().WithContext(ctx), originalTable, locationID), path, nil, yield)
	}

	// Pages over all of them need no directory rows.
	var after *FileLocation
	for {
		originals, err := l.LocationOriginalsPage(ctx, locationID, after, treePageSize)
		if err != nil || len(originals) == 0 {
			return err
		}
		if err := yield(originals); err != nil {
			return err
		}
		after = originals[len(originals)-1]
	}
}

// walkOriginals is WalkLocationOriginals without the directories that skip names, and the file or directory at
// path itself is not asked about.
func walkOriginals(tree *pathTree, path string, skip func(*FileLocation) bool, yield func([]*FileLocation) error) error {
	if path == "" {
		return walkBelow(tree, 0, skip, yield)
	}
	entries, err := entriesAt[FileLocation](tree, "entry.*", []string{path}, true)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir {
			err = walkBelow(tree, entry.ID, skip, yield)
		} else {
			err = yield([]*FileLocation{entry})
		}
		if err != nil {
			return err
		}
	}
	return nil
}
