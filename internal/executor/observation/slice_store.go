package observation

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
)

// sliceStore applies the manifest matching contract to one small request-owned batch of files.
type sliceStore struct {
	items []*Item
}

// NewSliceStore matches over items in memory; items must be ordinary files with unique paths.
func NewSliceStore(items []*Item) MatchStore {
	sorted := append([]*Item(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	return &sliceStore{items: sorted}
}

func (s *sliceStore) Claimed(_ context.Context, fileIDs []int64) (map[int64]bool, error) {
	claimed := make(map[int64]bool)
	for _, item := range s.items {
		if item.FileID != 0 && slices.Contains(fileIDs, item.FileID) {
			claimed[item.FileID] = true
		}
	}
	return claimed, nil
}

func (s *sliceStore) AtPaths(_ context.Context, paths []string) (map[string]*MatchCandidate, error) {
	found := make(map[string]*MatchCandidate, len(paths))
	for _, item := range s.items {
		if item.FileID == 0 && slices.Contains(paths, item.Path) {
			found[item.Path] = item.candidate()
		}
	}
	return found, nil
}

func (s *sliceStore) FindCandidate(_ context.Context, criteria MatchCriteria) (*MatchCandidate, error) {
	for _, item := range s.items {
		if item.FileID != 0 {
			continue
		}
		matched := false
		switch criteria.Kind {
		case MatchSignature:
			matched = len(item.Signature) != 0 && bytes.Equal(item.Signature, criteria.Signature)
		case MatchNative:
			matched = item.Evidence.SameObject(criteria.Evidence)
		default:
			return nil, fmt.Errorf("unsupported continuity match kind %d", criteria.Kind)
		}
		if matched {
			return item.candidate(), nil
		}
	}
	return nil, nil
}

func (i *Item) candidate() *MatchCandidate {
	return (&matchRow{ID: i.ID, Path: i.Path, Size: i.Size, Signature: i.Signature}).candidate()
}

func (s *sliceStore) Assign(_ context.Context, claims []Claim) error {
	for _, claim := range claims {
		index := slices.IndexFunc(s.items, func(item *Item) bool { return item.ID == claim.ID })
		if index < 0 {
			return fmt.Errorf("observation %d is not staged", claim.ID)
		}
		item := s.items[index]
		if item.FileID = claim.FileID; len(claim.Signature) != 0 {
			item.Signature = claim.Signature
		}
	}
	return nil
}

func (s *sliceStore) Pending(_ context.Context, after string, limit int) ([]Pending, error) {
	var pending []Pending
	for _, item := range s.items {
		if item.FileID == 0 && item.Path > after && len(pending) < limit {
			pending = append(pending, Pending{Path: item.Path, Signature: item.Signature, Evidence: item.Evidence})
		}
	}
	return pending, nil
}

func (s *sliceStore) Observed(_ context.Context, paths []string) (map[string]bool, error) {
	observed := make(map[string]bool, len(paths))
	for _, name := range paths {
		index := sort.Search(len(s.items), func(i int) bool { return s.items[i].Path >= name })
		observed[name] = index < len(s.items) && s.items[index].Path == name
	}
	return observed, nil
}
