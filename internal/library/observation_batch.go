package library

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

// publicationBatch bounds the rows one publication write transaction holds: the observations of
// one Location or the originals of one file operation.
const publicationBatch = 1000

// observationBatch holds the facts the unchanged decision needs for one batch: the originals at
// its observed paths and their retained evidence, with what admitting it has resolved and still has to
// insert. It belongs to one attempt of the batch's transaction.
type observationBatch struct {
	tree     *pathTree
	paths    map[string]*FileLocation
	tracking map[int64][]*FileTrackingKey
	// moving are the originals of Files observed at another path, by File ID, and vacated the directories
	// they left.
	moving  map[int64]*FileLocation
	vacated []int64
	// imported are the Files of the observations that match none, by path. created and evidence are the
	// originals and the tracking evidence that settle inserts.
	imported map[string]*File
	created  []*FileLocation
	evidence []*FileTrackingKey
}

func readObservationBatch(tx *gorm.DB, locationID int64, rows []*ObservedEntry) (*observationBatch, error) {
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			return nil, fmt.Errorf("missing observation")
		}
		paths = append(paths, row.Path)
	}
	tree := newPathTree(tx, originalTable, locationID)
	originals, err := originalsAt(tree, paths)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(originals))
	for _, original := range originals {
		ids = append(ids, original.FileID)
	}
	keys, err := (&Library{db: tx}).ReadFileTrackingKeys(tx.Statement.Context, ids)
	if err != nil {
		return nil, err
	}
	return &observationBatch{tree: tree, paths: originals, tracking: keys, moving: map[int64]*FileLocation{}}, nil
}

// matches reports whether p observes what the Library holds at its path.
func (b *observationBatch) matches(p *ObservedEntry) bool {
	previous := b.paths[p.Path]
	return previous != nil && MatchesOriginalObservation(previous, p, b.tracking[previous.FileID])
}

// prepare creates the directories of the observations that admit will write and the Files of those that match
// none, and reads the originals that it will move.
func (b *observationBatch) prepare(tx *gorm.DB, location *Location, rows []*ObservedEntry) error {
	var paths, added []string
	var ids []int64
	imports := newFileImport(tx)
	for _, p := range rows {
		// A File of this batch has no original yet when another observation looks for one to attach to.
		if p.FileID != 0 {
			imports.given[p.FileID] = true
		}
		if b.matches(p) {
			continue
		}
		paths = append(paths, p.Path)
		if b.paths[p.Path] != nil {
			continue
		}
		if p.FileID != 0 {
			ids = append(ids, p.FileID)
			continue
		}
		added = append(added, "Unforged/"+location.Name+"/"+p.Path)
	}
	if err := b.tree.ensure(paths); err != nil {
		return err
	}
	var err error
	if b.imported, err = imports.files(added); err != nil {
		return err
	}
	for batch := range slices.Chunk(ids, batchSize) {
		var moving []*FileLocation
		if err := tx.Where("file_id IN ?", batch).Find(&moving).Error; err != nil {
			return fmt.Errorf("read moving originals failed, %w", err)
		}
		for _, original := range moving {
			b.moving[original.FileID] = original
		}
	}
	return nil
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
		if err := lockRow(tx).First(&location, locationID).Error; err != nil {
			return err
		}
		facts, err := readObservationBatch(tx, locationID, rows)
		if err != nil {
			return err
		}
		if err := facts.prepare(tx, &location, rows); err != nil {
			return err
		}
		var admitted, covered []int64
		for _, p := range rows {
			if facts.matches(p) {
				previous := facts.paths[p.Path]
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
		if err := facts.settle(tx); err != nil {
			return err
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

// insertOriginals inserts new originals and the tracking evidence of Files that have none.
func insertOriginals(tx *gorm.DB, originals []*FileLocation, evidence []*FileTrackingKey) error {
	if len(originals) != 0 {
		if err := tx.CreateInBatches(originals, positionBatchSize).Error; err != nil {
			return fmt.Errorf("create originals failed, %w", err)
		}
	}
	if len(evidence) != 0 {
		if err := tx.CreateInBatches(evidence, positionBatchSize).Error; err != nil {
			return fmt.Errorf("create tracking evidence failed, %w", err)
		}
	}
	return nil
}

// settle inserts the originals and evidence that admit collected and removes the directories that moved
// originals left empty.
func (b *observationBatch) settle(tx *gorm.DB) error {
	if err := insertOriginals(tx, b.created, b.evidence); err != nil {
		return err
	}
	_, err := originalTable.removeEmpty(tx, b.vacated)
	return err
}

// admit records one observation without changing it; settle completes the batch. The caller's matching
// chose the File: a File it matched elsewhere in this Location moves its one original here, because
// matching assigns only paths no other original holds.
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
	// A File the observation gets here has no original and no tracking evidence: a new one, or one at its
	// path that nothing binds. Both are then only inserted.
	added := fileID == 0
	if added {
		fileID = b.imported["Unforged/"+location.Name+"/"+p.Path].ID
	}

	// Missing or differently scoped evidence retains content; contradictory native evidence invalidates it.
	signature := p.Signature
	unchanged := previous.Size == p.Size && previous.Mode == p.Mode && previous.MtimeNS == p.MtimeNS &&
		!NativeReplaced(b.tracking[previous.FileID], p.TrackingKeys)
	if len(signature) == 0 && unchanged {
		signature = previous.Signature
	}

	// Original and tracking changes settle together in the caller's transaction.
	original := &FileLocation{LocationID: location.ID, Path: p.Path, FileID: fileID, Size: p.Size, Mode: p.Mode,
		MtimeNS: p.MtimeNS, Signature: signature}
	original.ParentID, original.Name = b.tree.place(p.Path)
	if err := b.write(tx, original, previous); err != nil {
		return nil, err
	}
	if p.TrackingKeys != nil && (previous.FileID != fileID || !SameTrackingKeys(b.tracking[fileID], p.TrackingKeys)) {
		if added {
			b.evidence = append(b.evidence, trackingKeysOf(fileID, p.TrackingKeys)...)
		} else if err := replaceTrackingKeys(tx, fileID, p.TrackingKeys); err != nil {
			return nil, err
		}
		b.tracking[fileID] = p.TrackingKeys
	}
	b.paths[p.Path] = original
	return original, nil
}

// write records original: over previous, the same File's original at the same path, over the File's original at
// another path, or as a new row, which settle inserts with the others of the batch.
func (b *observationBatch) write(tx *gorm.DB, original, previous *FileLocation) error {
	if previous.FileID == original.FileID {
		// A newer observation of the same original writes only the facts that changed, leaving its place and
		// its signature's index entry alone, because every committed batch pays for each index page it touches.
		original.ID = previous.ID
		columns := []string{"size", "mode", "mtime_ns"}
		if !bytes.Equal(original.Signature, previous.Signature) {
			columns = append(columns, "signature")
		}
		return tx.Model(original).Select(columns).Updates(original).Error
	}
	moving := b.moving[original.FileID]
	if moving == nil {
		b.created = append(b.created, original)
		return nil
	}

	// Matching never offers the original of another Location, whose directories this transaction must not touch.
	if moving.LocationID != original.LocationID {
		return ErrLocationConflict
	}
	original.ID = moving.ID
	b.vacated = append(b.vacated, moving.ParentID)
	return tx.Model(original).Select("parent_id", "name", "path", "size", "mode", "mtime_ns", "signature").Updates(original).Error
}
