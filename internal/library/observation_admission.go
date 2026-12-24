package library

import (
	"context"
	"fmt"

	"gorm.io/gorm"
)

// NativeCandidates pages the Files whose retained native evidence names an observed object. A File
// whose original belongs to another Location is never eligible; one without an original is.
func (l *Library) NativeCandidates(ctx context.Context, locationID int64, observed []*FileTrackingKey, after int64, limit int) ([]*FileTrackingKey, error) {
	if len(observed) > 1000 || limit <= 0 || limit > 1000 {
		return nil, fmt.Errorf("invalid native candidate bounds")
	}
	groups := map[string][][]byte{}
	for _, key := range observed {
		if key.Kind == TrackingNative && key.Scope != "" && len(key.KeyValue) != 0 {
			groups[key.Scope] = append(groups[key.Scope], key.KeyValue)
		}
	}
	if len(groups) == 0 {
		return nil, nil
	}
	evidence := l.readDB().Session(&gorm.Session{NewDB: true})
	for scope, values := range groups {
		evidence = evidence.Or("file_tracking_keys.scope = ? AND file_tracking_keys.key_value IN ?", scope, values)
	}
	var keys []*FileTrackingKey
	err := l.readDB().WithContext(ctx).Model(&FileTrackingKey{}).
		Joins("LEFT JOIN file_locations ON file_locations.file_id = file_tracking_keys.file_id").
		Where("file_tracking_keys.kind = ? AND file_tracking_keys.file_id > ?", TrackingNative, after).
		Where("file_locations.file_id IS NULL OR file_locations.location_id = ?", locationID).
		Where(evidence).Select("file_tracking_keys.*").Order("file_tracking_keys.file_id").Limit(limit).Find(&keys).Error
	return keys, err
}

// SignatureCandidates pages this Location's originals with an observed signature; historical versions
// never lend their organization to new content.
func (l *Library) SignatureCandidates(ctx context.Context, locationID int64, signatures [][]byte, after int64, limit int) ([]*FileLocation, error) {
	if len(signatures) == 0 {
		return nil, nil
	}
	if len(signatures) > 1000 || limit <= 0 || limit > 1000 {
		return nil, fmt.Errorf("invalid signature candidate bounds")
	}
	// The unary plus keeps SQLite on the signature index: through a Location index it would read every
	// original of the Location for each page of signatures.
	var rows []*FileLocation
	err := l.readDB().WithContext(ctx).Where("+location_id = ? AND file_id > ? AND signature IN ?",
		locationID, after, signatures).Order("file_id").Limit(limit).Find(&rows).Error
	return rows, err
}

// AdmitObservations records fresh observations of known originals at their recorded paths in one
// transaction, writing only those whose facts changed.
func (l *Library) AdmitObservations(ctx context.Context, locationID int64, observations []*ObservedEntry) ([]*FileLocation, error) {
	if len(observations) == 0 || len(observations) > publicationBatch {
		return nil, fmt.Errorf("admit between 1 and %d observations", publicationBatch)
	}
	_, results, err := l.publishObservationBatch(ctx, locationID, observations, false)
	return results, err
}
