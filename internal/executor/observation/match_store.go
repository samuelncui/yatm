package observation

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"gorm.io/gorm"
)

type matchStore struct {
	// walk selects the scope through the scope column's own index, keyed leaves the index to another key.
	walk, keyed *gorm.DB
}

// NewMatchStore adapts the rows of db whose scope column equals value to continuity matching.
// Both Item and Scan Entry own the same id, path, matched_file_id, matched_change,
// observed_size, observed_signature and observed_native_* column contract; their remaining
// fields and persistence lifetimes stay independent.
func NewMatchStore(db *gorm.DB, column string, value any) MatchStore {
	// Without statistics SQLite takes an index of the scope before a more selective one, and then reads
	// every row of the scope for each statement. The unary plus keeps a condition off its index.
	db = db.Session(&gorm.Session{})
	return &matchStore{walk: db.Where(column+" = ?", value), keyed: db.Where("+"+column+" = ?", value)}
}

func (s *matchStore) Claimed(ctx context.Context, fileIDs []int64) (map[int64]bool, error) {
	var found []int64
	if err := s.byKey(ctx).Where("matched_file_id IN ?", fileIDs).Pluck("matched_file_id", &found).Error; err != nil {
		return nil, err
	}
	claimed := make(map[int64]bool, len(found))
	for _, id := range found {
		claimed[id] = true
	}
	return claimed, nil
}

// matchRow is the part of a manifest row that matching reads and assigns.
type matchRow struct {
	ID        int64
	FileID    int64 `gorm:"column:matched_file_id"`
	Path      string
	Size      int64  `gorm:"column:observed_size"`
	Signature []byte `gorm:"column:observed_signature"`
}

func (r *matchRow) candidate() *MatchCandidate {
	// The signature names the content hash; a row without one has none.
	hash, _ := entity.SignatureSHA256(r.Signature)
	return &MatchCandidate{ID: r.ID, Path: r.Path, Size: r.Size, Hash: hash}
}

func (s *matchStore) AtPaths(ctx context.Context, paths []string) (map[string]*MatchCandidate, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	// The unary plus leaves the index to the paths, since most rows may be unassigned.
	var rows []matchRow
	if err := s.query(ctx).Where("path IN ? AND +matched_file_id = 0 AND matched_change != ?", paths, entity.ScanChange_SCAN_CHANGE_REMOVED).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	found := make(map[string]*MatchCandidate, len(rows))
	for _, row := range rows {
		found[row.Path] = row.candidate()
	}
	return found, nil
}

func (s *matchStore) FindCandidate(ctx context.Context, criteria MatchCriteria) (*MatchCandidate, error) {
	// A signature or native key names few rows: its index must win over the scope and over the unassigned rows.
	query, err := matchQuery(s.byKey(ctx).Where("+matched_file_id = 0 AND matched_change != ?", entity.ScanChange_SCAN_CHANGE_REMOVED), criteria)
	if err != nil {
		return nil, err
	}
	var row matchRow
	if err := query.Order("path").Limit(1).Find(&row).Error; err != nil {
		return nil, err
	}
	if row.ID == 0 {
		return nil, nil
	}
	return row.candidate(), nil
}

func (s *matchStore) Assign(ctx context.Context, claims []Claim) error {
	assigned, signed := make([]*matchRow, 0, len(claims)), make([]*matchRow, 0, len(claims))
	for _, claim := range claims {
		row := &matchRow{ID: claim.ID, FileID: claim.FileID, Signature: claim.Signature}
		if assigned = append(assigned, row); len(claim.Signature) != 0 {
			signed = append(signed, row)
		}
	}
	return s.query(ctx).Transaction(func(tx *gorm.DB) error {
		if err := resource.UpdateRows(tx, signed, "id", "observed_signature"); err != nil {
			return err
		}
		return resource.UpdateRows(tx, assigned, "id", "matched_file_id")
	})
}

func (s *matchStore) Pending(ctx context.Context, after string, limit int) ([]Pending, error) {
	var rows []struct {
		Path      string
		Signature []byte   `gorm:"column:observed_signature"`
		Evidence  Evidence `gorm:"embedded;embeddedPrefix:observed_native_"`
	}
	// Most entries match no File yet. The unary plus keeps SQLite from reading them all through the File
	// index and sorting them again for every page; the path index has this order.
	err := s.query(ctx).Where("+matched_file_id = 0 AND matched_change != ? AND path > ?", entity.ScanChange_SCAN_CHANGE_REMOVED, after).
		Order("path").Limit(limit).Find(&rows).Error
	pending := make([]Pending, 0, len(rows))
	for _, row := range rows {
		pending = append(pending, Pending{Path: row.Path, Signature: row.Signature, Evidence: row.Evidence})
	}
	return pending, err
}

func (s *matchStore) Observed(ctx context.Context, paths []string) (map[string]bool, error) {
	observed := make(map[string]bool, len(paths))
	if len(paths) == 0 {
		return observed, nil
	}
	var found []string
	if err := s.query(ctx).Where("path IN ?", paths).Pluck("path", &found).Error; err != nil {
		return nil, err
	}
	for _, name := range found {
		observed[name] = true
	}
	return observed, nil
}

func (s *matchStore) query(ctx context.Context) *gorm.DB {
	return s.walk.WithContext(ctx).Session(&gorm.Session{})
}

// byKey is the scope of a statement that another key narrows.
func (s *matchStore) byKey(ctx context.Context) *gorm.DB {
	return s.keyed.WithContext(ctx).Session(&gorm.Session{})
}

func matchQuery(query *gorm.DB, criteria MatchCriteria) (*gorm.DB, error) {
	switch criteria.Kind {
	case MatchSignature:
		return query.Where("observed_signature = ?", criteria.Signature), nil
	case MatchNative:
		key := criteria.Evidence
		return query.Where("observed_native_scope = ? AND observed_native_key = ? AND observed_native_birth_ns = ? AND observed_native_generation = ?",
			key.Scope, key.Key, key.BirthNS, key.Generation), nil
	default:
		return nil, fmt.Errorf("unsupported continuity match kind %d", criteria.Kind)
	}
}
