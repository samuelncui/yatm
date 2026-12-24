package library

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// publicationBatch bounds the rows one publication write transaction holds: the observations of
// one Location or the originals of one file operation.
const publicationBatch = 1000

// observationBatch holds the facts the unchanged decision needs for one batch: the originals at
// its observed paths and their retained evidence.
type observationBatch struct {
	paths    map[string]*FileLocation
	tracking map[int64][]*FileTrackingKey
}

func readObservationBatch(tx *gorm.DB, locationID int64, rows []*ObservedEntry) (*observationBatch, error) {
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("missing observation")
		}
		paths = append(paths, row.Path)
	}
	local := &Library{db: tx}
	originals, err := local.ReadFileOriginalsAt(tx.Statement.Context, locationID, paths)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(originals))
	for _, original := range originals {
		ids = append(ids, original.FileID)
	}
	keys, err := local.ReadFileTrackingKeys(tx.Statement.Context, ids)
	if err != nil {
		return nil, err
	}
	return &observationBatch{paths: originals, tracking: keys}, nil
}

// publishObservationBatch records one bounded batch of observations of one Location in its own
// transaction and returns their originals in batch order. Unchanged observations write nothing;
// changed originals publish with the Location revision, so each batch is valid on its own.
// Covered-version reconciliation follows the changed originals, or every original of the batch
// when everyOriginal is set. The entries themselves are left unchanged.
func (l *Library) publishObservationBatch(ctx context.Context, locationID int64, rows []*ObservedEntry, everyOriginal bool) (*Location, []*FileLocation, error) {
	var location Location
	results := make([]*FileLocation, 0, len(rows))
	err := resource.WriteTransaction(l.db.WithContext(ctx), func(tx *gorm.DB) error {
		results = results[:0]
		if err := tx.First(&location, locationID).Error; err != nil {
			return err
		}
		facts, err := readObservationBatch(tx, locationID, rows)
		if err != nil {
			return err
		}
		var admitted, covered []int64
		for _, p := range rows {
			previous := facts.paths[p.Path]
			var keys []*FileTrackingKey
			if previous != nil {
				keys = facts.tracking[previous.FileID]
			}
			if MatchesOriginalObservation(previous, p, keys) {
				results = append(results, previous)
				if everyOriginal {
					covered = append(covered, previous.FileID)
				}
				continue
			}
			original, err := facts.admit(tx, &location, p)
			if err != nil {
				return err
			}
			results = append(results, original)
			admitted = append(admitted, original.FileID)
		}
		// Only published originals can gain coverage from this observation batch. Naming their Files too keeps
		// PostgreSQL from reading every File while a first Scan fills the table faster than its statistics.
		if covered = append(covered, admitted...); len(covered) != 0 {
			if err := reconcileCoveredVersions(tx, tx.Where("file_id IN ? AND files.id IN ?", covered, covered)); err != nil {
				return err
			}
		}
		if len(admitted) == 0 {
			return nil
		}
		return tx.Save(&location).Error
	})
	if err != nil {
		return nil, nil, err
	}
	return &location, results, nil
}

// admit records one observation without changing it. The caller's matching chose the File: a File
// it matched elsewhere in this Location moves its one original here, because matching assigns only
// paths no other original holds.
func (b *observationBatch) admit(tx *gorm.DB, location *Location, p *ObservedEntry) (*FileLocation, error) {
	if !fs.FileMode(p.Mode).IsRegular() || p.Size < 0 {
		return nil, fmt.Errorf("invalid file observation")
	}
	if err := entity.ValidateRelativePath(p.Path); err != nil {
		return nil, err
	}
	previous := b.paths[p.Path]
	if previous == nil {
		previous = &FileLocation{}
	}
	fileID := p.FileID
	if fileID == 0 {
		fileID = previous.FileID
	}
	if previous.FileID != 0 && previous.FileID != fileID {
		return nil, ErrLocationConflict
	}
	if fileID == 0 {
		file, err := createImportedFile(tx, "Unforged/"+location.Name+"/"+p.Path)
		if err != nil {
			return nil, err
		}
		fileID = file.ID
	}

	// Missing or differently scoped evidence retains content; contradictory native evidence invalidates it.
	signature := p.Signature
	unchanged := previous.Size == p.Size && previous.Mode == p.Mode && previous.MtimeNS == p.MtimeNS &&
		!NativeReplaced(b.tracking[previous.FileID], p.TrackingKeys)
	if len(signature) == 0 && unchanged {
		signature = previous.Signature
	}

	// Original and tracking changes settle together in the caller's transaction. A newer observation
	// of the same original writes only the facts that changed, leaving its path and signature index
	// entries alone, because every committed batch pays for each index page it touches.
	original := &FileLocation{FileID: fileID, LocationID: location.ID, Path: p.Path, Size: p.Size, Mode: p.Mode,
		MtimeNS: p.MtimeNS, Signature: signature}
	if err := saveObservedOriginal(tx, original, previous).Error; err != nil {
		return nil, err
	}
	if p.TrackingKeys != nil && (previous.FileID != fileID || !SameTrackingKeys(b.tracking[fileID], p.TrackingKeys)) {
		if err := replaceTrackingKeys(tx, fileID, p.TrackingKeys); err != nil {
			return nil, err
		}
		b.tracking[fileID] = p.TrackingKeys
	}
	b.paths[p.Path] = original
	return original, nil
}

// saveObservedOriginal records original, which replaces previous when that is the same File's
// original at the same path, and creates or moves it otherwise.
func saveObservedOriginal(tx *gorm.DB, original, previous *FileLocation) *gorm.DB {
	if previous.FileID != original.FileID {
		return tx.Save(original)
	}
	columns := []string{"size", "mode", "mtime_ns"}
	if !bytes.Equal(original.Signature, previous.Signature) {
		columns = append(columns, "signature")
	}
	return tx.Model(original).Select(columns).Updates(original)
}
