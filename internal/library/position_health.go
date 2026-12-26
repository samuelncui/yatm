package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// PositionHealthObservation is a completed physical observation of archive inventory.
type PositionHealthObservation struct {
	PositionID  int64
	Health      entity.PositionHealth
	CheckedAtNS int64
	JobID       int64
}

// PublishPositionHealth records completed physical checks of regular Positions, all or none, in one write.
func (l *Library) PublishPositionHealth(ctx context.Context, observations ...*PositionHealthObservation) error {
	for _, observation := range observations {
		if err := validatePositionHealth(observation); err != nil {
			return err
		}
	}
	if len(observations) == 0 {
		return nil
	}
	return resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		for _, observation := range observations {
			if err := publishPositionHealth(tx, observation); err != nil {
				return err
			}
		}
		return nil
	})
}

func validatePositionHealth(observation *PositionHealthObservation) error {
	// Inventory edits and imports cannot manufacture verification.
	if observation == nil || observation.PositionID <= 0 {
		return fmt.Errorf("Position health observation is invalid")
	}
	if observation.CheckedAtNS == 0 {
		return fmt.Errorf("Position health check time is missing")
	}
	switch observation.Health {
	case entity.PositionHealth_POSITION_HEALTH_HEALTHY, entity.PositionHealth_POSITION_HEALTH_DAMAGED,
		entity.PositionHealth_POSITION_HEALTH_MISSING, entity.PositionHealth_POSITION_HEALTH_UNREADABLE:
	default:
		return fmt.Errorf("Position health observation is unsupported, health=%s", observation.Health)
	}
	return nil
}

func publishPositionHealth(tx *gorm.DB, observation *PositionHealthObservation) error {
	// Update only observation columns; the expected content facts remain untouched.
	result := tx.Model(&Position{}).Where("id = ? AND is_dir = ?", observation.PositionID, false).
		Updates(map[string]any{
			"health_status": observation.Health,
			"health_detail": &entity.PositionHealthDetail{CheckedAtNs: observation.CheckedAtNS, JobId: observation.JobID},
		})
	if result.Error != nil {
		return fmt.Errorf("publish Position health failed, %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("publish Position health failed, regular Position %d is missing", observation.PositionID)
	}
	return nil
}

// RestoreCandidateHealth lists the Position health a Restore may read: healthy copies, plus known
// damaged or unreadable copies only when the request allows them.
func RestoreCandidateHealth(allowDamaged bool) []entity.PositionHealth {
	health := []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_HEALTHY}
	if allowDamaged {
		health = append(health, entity.PositionHealth_POSITION_HEALTH_DAMAGED, entity.PositionHealth_POSITION_HEALTH_UNREADABLE)
	}
	return health
}

// PositionRestoreEligible excludes copies known to be unusable.
func PositionRestoreEligible(health entity.PositionHealth) bool {
	return slices.Contains(RestoreCandidateHealth(false), health)
}

// UnusablePositionHealth lists every recorded health PositionRestoreEligible excludes.
func UnusablePositionHealth() []entity.PositionHealth {
	var health []entity.PositionHealth
	for value := range entity.PositionHealth_name {
		if h := entity.PositionHealth(value); h != entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED && !PositionRestoreEligible(h) {
			health = append(health, h)
		}
	}
	slices.Sort(health)
	return health
}

// ContentMedia lists, for each signature, the distinct Media holding a regular Position of that
// content that Restore may read; the list length is the content's Media count. Several copies on one
// Media count once, and damaged, unreadable or missing copies do not count. Callers pass a bounded
// batch of known signatures.
func (l *Library) ContentMedia(ctx context.Context, signatures [][]byte) (map[string][]int64, error) {
	result := make(map[string][]int64, len(signatures))
	if len(signatures) == 0 {
		return result, nil
	}
	var rows []struct {
		Signature []byte
		MediaID   int64
	}
	if err := l.readDB().WithContext(ctx).Model(ModelPosition).Distinct("signature", "media_id").
		Where("signature IN ? AND is_dir = ? AND health_status IN ?", signatures, false, RestoreCandidateHealth(false)).
		Order("media_id").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("count content Media failed, %w", err)
	}
	for _, row := range rows {
		key := string(row.Signature)
		result[key] = append(result[key], row.MediaID)
	}
	return result, nil
}

// CountReachedContent counts the originals whose recorded content signature is already held by at
// least target Media. Missing originals and unknown content never count.
func (l *Library) CountReachedContent(ctx context.Context, originals []*FileLocation, target uint32) (int64, error) {
	signatures := make([][]byte, 0, len(originals))
	for _, original := range originals {
		if original != nil && len(original.Signature) > 0 {
			signatures = append(signatures, original.Signature)
		}
	}
	media, err := l.ContentMedia(ctx, signatures)
	if err != nil {
		return 0, err
	}
	var count int64
	for _, signature := range signatures {
		if len(media[string(signature)]) >= int(target) {
			count++
		}
	}
	return count, nil
}
