package library

import (
	"bytes"

	"gorm.io/gorm"
)

// MatchesOriginalObservation applies the same content-basis rule to already batched facts.
func MatchesOriginalObservation(previous *FileLocation, p *ObservedEntry, keys []*FileTrackingKey) bool {
	if !matchesObservationContent(previous, p) {
		return false
	}
	return p.TrackingKeys == nil || SameTrackingKeys(keys, p.TrackingKeys)
}

func matchesObservationContent(previous *FileLocation, p *ObservedEntry) bool {
	if previous == nil || p == nil || previous.FileID == 0 || previous.Size != p.Size || previous.Mode != p.Mode || previous.MtimeNS != p.MtimeNS {
		return false
	}
	if p.FileID != 0 && previous.FileID != p.FileID {
		return false
	}
	if len(p.Signature) > 0 && !bytes.Equal(p.Signature, previous.Signature) {
		return false
	}
	return true
}

func admitObservation(tx *gorm.DB, location *Location, p *ObservedEntry) (*FileLocation, error) {
	rows := []*ObservedEntry{p}
	facts, err := readObservationBatch(tx, location.ID, rows)
	if err != nil {
		return nil, err
	}
	if err := facts.prepare(tx, rows); err != nil {
		return nil, err
	}
	original, err := facts.admit(tx, location, p)
	if err != nil {
		return nil, err
	}
	if _, err := originalTable.removeEmpty(tx, facts.vacated); err != nil {
		return nil, err
	}
	if err := reconcileCoveredVersions(tx, tx.Where("file_id = ?", original.FileID)); err != nil {
		return nil, err
	}
	return original, nil
}

// replaceTrackingKeys publishes explicitly supplied evidence; callers decide whether nil means retain.
func replaceTrackingKeys(tx *gorm.DB, fileID int64, keys []*FileTrackingKey) error {
	// Replacement is atomic with its original association in the caller's metadata transaction.
	if err := tx.Where("file_id = ?", fileID).Delete(&FileTrackingKey{}).Error; err != nil {
		return err
	}
	for _, key := range keys {
		stored := *key
		stored.FileID = fileID
		if err := tx.Create(&stored).Error; err != nil {
			return err
		}
	}
	return nil
}
