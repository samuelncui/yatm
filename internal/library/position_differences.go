package library

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// ValidateResolution checks the choices that resolve a Media's pending differences: each is
// unspecified or a known choice, and at least one is given.
func ValidateResolution(changed entity.ScanContentChoice, vanished entity.ScanVanishedChoice) error {
	if _, ok := entity.ScanContentChoice_name[int32(changed)]; !ok {
		return fmt.Errorf("invalid changed choice %d", changed)
	}
	if _, ok := entity.ScanVanishedChoice_name[int32(vanished)]; !ok {
		return fmt.Errorf("invalid vanished choice %d", vanished)
	}
	if changed == entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED && vanished == entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED {
		return fmt.Errorf("resolving pending differences needs a changed or vanished choice")
	}
	return nil
}

// ResolveDifferences resolves a Media's pending differences in one Library transaction, each kind
// with its choice applied to all its copies; an unspecified choice leaves that kind pending. It
// returns the number of copies it resolved.
func (l *Library) ResolveDifferences(
	ctx context.Context, mediaID int64, changed entity.ScanContentChoice, vanished entity.ScanVanishedChoice,
) (int64, error) {
	if err := ValidateResolution(changed, vanished); err != nil {
		return 0, err
	}

	// Only the kinds with a choice are read; the others stay pending.
	var health []entity.PositionHealth
	if changed != entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED {
		health = append(health, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED)
	}
	if vanished != entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_UNSPECIFIED {
		health = append(health, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED)
	}

	// Nothing to resolve changes nothing. Only taking current content or removing records changes
	// paths, sizes or content.
	var pending int64
	if err := l.readDB().WithContext(ctx).Model(ModelPosition).Where("media_id = ? AND is_dir = ? AND health_status IN ?", mediaID, false, health).
		Count(&pending).Error; err != nil {
		return 0, fmt.Errorf("count pending Media Positions failed, media_id=%d, %w", mediaID, err)
	}
	if pending == 0 {
		if err := l.readDB().WithContext(ctx).First(new(Media), mediaID).Error; err != nil {
			return 0, fmt.Errorf("read Media failed, media_id=%d, %w", mediaID, err)
		}
		return 0, nil
	}
	structural := changed == entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT || vanished == entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE

	// The pending copies are read in pages through the transaction that resolves them; a repeated
	// transaction counts again from zero.
	var resolved int64
	if _, err := l.applyScan(ctx, mediaID, 0, structural, func(tx *gorm.DB) ScanApplications {
		resolved = 0
		return func(ctx context.Context, additions bool, yield func(*ScanApplication) error) error {
			if additions {
				return nil
			}
			var after int64
			for {
				var page []*Position
				if err := tx.WithContext(ctx).Where("media_id = ? AND is_dir = ? AND health_status IN ? AND id > ?", mediaID, false, health, after).
					Order("id").Limit(batchSize).Find(&page).Error; err != nil {
					return fmt.Errorf("read pending Media Positions failed, media_id=%d, %w", mediaID, err)
				}
				if len(page) == 0 {
					return nil
				}
				for _, position := range page {
					if err := yield(resolution(position, changed, vanished)); err != nil {
						return err
					}
					resolved++
				}
				after = page[len(page)-1].ID
			}
		}
	}); err != nil {
		return 0, err
	}
	return resolved, nil
}

// PendingDifference reports a health that holds a pending difference.
func PendingDifference(health entity.PositionHealth) bool {
	return health == entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED || health == entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED
}

// resolution decides how one pending copy is resolved by the choice of its kind. The copy keeps the
// check that found its difference.
func resolution(position *Position, changed entity.ScanContentChoice, vanished entity.ScanVanishedChoice) *ScanApplication {
	check := &entity.PositionHealthDetail{CheckedAtNs: position.HealthDetail.GetCheckedAtNs(), JobId: position.HealthDetail.GetJobId()}
	application := &ScanApplication{PositionID: position.ID, Detail: check}
	switch {
	case position.HealthStatus == entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED && vanished == entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE:
		application.Action = ScanRemove
	case position.HealthStatus == entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED:
		application.Action, application.Health = ScanCheck, entity.PositionHealth_POSITION_HEALTH_MISSING
	case changed == entity.ScanContentChoice_SCAN_CONTENT_CHOICE_TAKE_CURRENT:
		// The record takes the content the read found, and is healthy.
		application.Action, application.Entry = ScanReplace, observedEntry(position.Path, position.HealthDetail.GetObserved())
	default:
		application.Action, application.Health = ScanCheck, entity.PositionHealth_POSITION_HEALTH_DAMAGED
	}
	return application
}
