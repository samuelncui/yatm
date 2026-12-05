package library

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// RelocateOriginal is an explicit association change, never a filesystem move. A dry run validates
// the same File and path and changes nothing.
func (l *Library) RelocateOriginal(ctx context.Context, fileID int64, locationID int64, observation *ObservedEntry, dryRun bool) error {
	if observation == nil {
		return fmt.Errorf("original observation is missing")
	}
	// Validate the File and the occupied path before any write.
	db := l.readDB().WithContext(ctx)
	var file fileRow
	if err := db.First(&file, fileID).Error; err != nil {
		return err
	}
	if file.Kind != entity.FileKind_FILE_KIND_REGULAR {
		return fmt.Errorf("only ordinary Files have originals")
	}
	var old FileLocation
	if err := db.Where("file_id = ?", fileID).Limit(1).Find(&old).Error; err != nil {
		return err
	}
	if err := db.First(&Location{}, locationID).Error; err != nil {
		return err
	}
	var occupied FileLocation
	if err := db.Where("location_id = ? AND path = ?", locationID, observation.Path).Limit(1).Find(&occupied).Error; err != nil {
		return err
	}
	if occupied.FileID != 0 && occupied.FileID != fileID {
		return fmt.Errorf("selected path belongs to another File: %w", ErrLocationConflict)
	}
	if dryRun {
		return nil
	}

	// The File's original moves as one fact: retiring the old original and tracking evidence and
	// admitting the new observation commit together with the Location revisions, so a failure never
	// leaves the File with neither. Organization and history stay.
	observation.FileID = fileID
	return resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		var location Location
		if err := tx.First(&location, locationID).Error; err != nil {
			return err
		}
		if err := retireOriginals(tx, []int64{fileID}); err != nil {
			return err
		}
		if _, err := admitObservation(tx, &location, observation); err != nil {
			return err
		}
		if old.FileID != 0 && old.LocationID != location.ID {
			var previousLocation Location
			if err := tx.First(&previousLocation, old.LocationID).Error; err != nil {
				return err
			}
			if err := tx.Save(&previousLocation).Error; err != nil {
				return err
			}
		}
		return tx.Save(&location).Error
	})
}
