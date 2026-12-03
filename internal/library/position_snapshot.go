package library

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// SnapshotMediaPositions reads a consistent, bounded regular-file inventory without physical I/O.
func (l *Library) SnapshotMediaPositions(ctx context.Context, mediaID int64, yield func(*Position) error) error {
	if yield == nil {
		return fmt.Errorf("Media inventory consumer is missing")
	}
	return l.readDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Keep the snapshot open while only bounded metadata pages cross the Job boundary.
		var after int64
		for {
			var positions []*Position
			if err := tx.Where("media_id = ? AND is_dir = ? AND id > ?", mediaID, false, after).
				Order("id").Limit(batchSize).Find(&positions).Error; err != nil {
				return fmt.Errorf("read Media inventory snapshot failed, after=%d, %w", after, err)
			}
			if len(positions) == 0 {
				return nil
			}
			for _, position := range positions {
				if err := yield(position); err != nil {
					return err
				}
				after = position.ID
			}
		}
	})
}

// ReadMediaPositions returns the regular-file Positions of one Media by ID, which a caller reads in
// bounded pages of IDs it already holds.
func (l *Library) ReadMediaPositions(ctx context.Context, mediaID int64, ids []int64) (map[int64]*Position, error) {
	var positions []*Position
	if err := l.readDB().WithContext(ctx).Where("media_id = ? AND is_dir = ? AND id IN ?", mediaID, false, ids).
		Find(&positions).Error; err != nil {
		return nil, fmt.Errorf("read Media positions failed, media_id=%d, %w", mediaID, err)
	}
	byID := make(map[int64]*Position, len(positions))
	for _, position := range positions {
		byID[position.ID] = position
	}
	return byID, nil
}
