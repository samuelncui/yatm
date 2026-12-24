package library

import (
	"context"
	"fmt"
	"slices"

	"gorm.io/gorm"
)

// SnapshotMediaPositions reads a bounded regular-file inventory without physical I/O.
func (l *Library) SnapshotMediaPositions(ctx context.Context, mediaID int64, yield func(*Position) error) error {
	if yield == nil {
		return fmt.Errorf("Media inventory consumer is missing")
	}

	// The Media is leased while it is read, so its copies are listed once, in ID order; only bounded pages
	// cross the Job boundary.
	db := l.readDB().WithContext(ctx)
	var ids []int64
	if err := db.Model(ModelPosition).Where("media_id = ? AND is_dir = ?", mediaID, false).
		Order("id").Pluck("id", &ids).Error; err != nil {
		return fmt.Errorf("list Media inventory snapshot failed, media_id=%d, %w", mediaID, err)
	}
	return readListedPositions(db, ids, yield)
}

// readListedPositions yields the Positions of ids in the order of ids, reading one bounded page at a time.
// Work over all copies of a Media lists their IDs once and reads them here, because a query that pages over
// them sorts every remaining copy again for each page where no index holds that order. A Position that is
// gone since it was listed is left out.
func readListedPositions(db *gorm.DB, ids []int64, yield func(*Position) error) error {
	for page := range slices.Chunk(ids, batchSize) {
		var positions []*Position
		if err := db.Where("id IN ?", page).Find(&positions).Error; err != nil {
			return fmt.Errorf("read listed Positions failed, first_id=%d, %w", page[0], err)
		}

		// The rows arrive in any order.
		byID := make(map[int64]*Position, len(positions))
		for _, position := range positions {
			byID[position.ID] = position
		}
		for _, id := range page {
			position, found := byID[id]
			if !found {
				continue
			}
			if err := yield(position); err != nil {
				return err
			}
		}
	}
	return nil
}

// ReadMediaPositions returns the regular-file Positions of one Media by ID, which a caller reads in
// bounded pages of IDs it already holds.
func (l *Library) ReadMediaPositions(ctx context.Context, mediaID int64, ids []int64) (map[int64]*Position, error) {
	// Only the IDs select the rows: a condition on the Media as well can make SQLite read all of its copies
	// through a Media index instead of these rows by primary key.
	var positions []*Position
	if err := l.readDB().WithContext(ctx).Where("id IN ?", ids).Find(&positions).Error; err != nil {
		return nil, fmt.Errorf("read Media positions failed, media_id=%d, %w", mediaID, err)
	}
	byID := make(map[int64]*Position, len(positions))
	for _, position := range positions {
		if position.MediaID != mediaID || position.IsDir {
			continue
		}
		byID[position.ID] = position
	}
	return byID, nil
}
