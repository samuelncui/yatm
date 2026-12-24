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
	if err := facts.prepare(tx, location, rows); err != nil {
		return nil, err
	}
	original, err := facts.admit(tx, location, p)
	if err != nil {
		return nil, err
	}
	if err := facts.settle(tx); err != nil {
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
	if len(keys) == 0 {
		return nil
	}
	return tx.Create(trackingKeysOf(fileID, keys)).Error
}

// trackingKeysOf returns keys as the evidence of the File.
func trackingKeysOf(fileID int64, keys []*FileTrackingKey) []*FileTrackingKey {
	stored := make([]*FileTrackingKey, 0, len(keys))
	for _, key := range keys {
		stored = append(stored, &FileTrackingKey{FileID: fileID, Kind: key.Kind, Scope: key.Scope, KeyValue: key.KeyValue})
	}
	return stored
}
