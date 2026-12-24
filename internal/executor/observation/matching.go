package observation

import (
	"bytes"
	"context"
	"slices"

	"github.com/sirupsen/logrus"
)

// matcher is one rule. claim assigns the originals of a page to the observations that continue them, and calls
// matched for each.
type matcher struct {
	name  string
	claim func(ctx context.Context, store MatchStore, page []*Original, matched func(*Original, *MatchCandidate)) error
}

// Each complete global round precedes the next rule; later evidence never overrides a match.
var relocationMatchers = []matcher{
	{"path", matchPaths},
	{"signature", matchEach(func(old *Original) (MatchCriteria, bool) {
		return MatchCriteria{Kind: MatchSignature, Signature: old.Signature}, len(old.Signature) != 0
	})},
	{"native identity", matchEach(func(old *Original) (MatchCriteria, bool) {
		return MatchCriteria{Kind: MatchNative, Evidence: old.Evidence}, len(old.Evidence.Key) != 0 && old.Evidence.Scope != ""
	})},
}

// matchPaths claims the observations of a page together, because no two originals share a path.
func matchPaths(ctx context.Context, store MatchStore, page []*Original, matched func(*Original, *MatchCandidate)) error {
	paths := make([]string, 0, len(page))
	for _, old := range page {
		if old.Path != "" {
			paths = append(paths, old.Path)
		}
	}
	found, err := store.AtPaths(ctx, paths)
	if err != nil {
		return err
	}
	claims := make([]Claim, 0, len(found))
	for _, old := range page {
		if item := found[old.Path]; item != nil {
			claims = append(claims, claimOf(old, item))
			matched(old, item)
		}
	}
	return store.Assign(ctx, claims)
}

// matchEach claims for one original at a time, because several may name the same observation and the first takes it.
func matchEach(criteria func(*Original) (MatchCriteria, bool)) func(context.Context, MatchStore, []*Original, func(*Original, *MatchCandidate)) error {
	return func(ctx context.Context, store MatchStore, page []*Original, matched func(*Original, *MatchCandidate)) error {
		for _, old := range page {
			value, ok := criteria(old)
			if !ok {
				continue
			}
			item, err := store.FindCandidate(ctx, value)
			if err != nil {
				return err
			}
			if item == nil {
				continue
			}
			if err := store.Assign(ctx, []Claim{claimOf(old, item)}); err != nil {
				return err
			}
			matched(old, item)
		}
		return nil
	}
}

// Claim assigns a File to an observation. Signature, unless empty, replaces the observed one.
type Claim struct {
	ID, FileID int64
	Signature  []byte
}

// claimOf keeps a producer-generated opaque signature through a relocation when the observed content agrees.
func claimOf(original *Original, item *MatchCandidate) Claim {
	claim := Claim{ID: item.ID, FileID: original.FileID}
	if len(original.Signature) != 0 && len(original.Hash) == 32 && original.Size == item.Size && bytes.Equal(original.Hash, item.Hash) {
		claim.Signature = original.Signature
	}
	return claim
}

type MatchKind uint8

const (
	MatchSignature MatchKind = iota + 1
	MatchNative
)

// MatchCriteria contains one deterministic continuity rule. Each durable manifest maps
// these facts to the columns it owns instead of sharing an implicit SQL row shape.
type MatchCriteria struct {
	Kind      MatchKind
	Signature []byte
	Evidence  Evidence
}

// MatchCandidate contains only the observed facts needed to claim one manifest row.
type MatchCandidate struct {
	ID   int64
	Path string
	Size int64
	Hash []byte
}

// Pending is an unassigned observation whose evidence selects relocation candidates.
type Pending struct {
	Path      string
	Signature []byte
	Evidence  Evidence
}

// MatchStore is the persistence seam between continuity policy and an owning manifest.
// Implementations scope every operation to the same staged observation set.
type MatchStore interface {
	// Claimed returns those of the Files that an observation is assigned to.
	Claimed(context.Context, []int64) (map[int64]bool, error)
	// AtPaths returns the unassigned, present observations at the paths, by path.
	AtPaths(context.Context, []string) (map[string]*MatchCandidate, error)
	// FindCandidate returns the first unassigned, present observation in path order with the evidence, or nil.
	FindCandidate(context.Context, MatchCriteria) (*MatchCandidate, error)
	Assign(context.Context, []Claim) error
	// Pending pages unassigned, present observations in path order after the given path.
	Pending(context.Context, string, int) ([]Pending, error)
	// Observed reports which of the paths the manifest holds, including positively absent ones.
	Observed(context.Context, []string) (map[string]bool, error)
}

// Match assigns existing File identities only after the caller stages the complete eligible scope.
// The caller excludes unobserved, inaccessible and otherwise ineligible original associations.
type Candidates func(context.Context, int64, int) ([]*Original, error)

func Match(ctx context.Context, store MatchStore, candidates Candidates, logger logrus.FieldLogger) error {
	// Consume the old Files in stable, bounded global rounds.
	for _, rule := range relocationMatchers {
		var after int64
		for {
			old, err := candidates(ctx, after, BatchSize)
			if err != nil {
				return err
			}
			if len(old) == 0 {
				break
			}
			if err := rule.match(ctx, store, old, logger); err != nil {
				return err
			}
			after = old[len(old)-1].FileID
		}
	}
	return nil
}

func (m matcher) match(ctx context.Context, store MatchStore, page []*Original, logger logrus.FieldLogger) error {
	// A File occurs once in a round, so no match of the page claims another File of it.
	ids := make([]int64, 0, len(page))
	for _, original := range page {
		ids = append(ids, original.FileID)
	}
	claimed, err := store.Claimed(ctx, ids)
	if err != nil {
		return err
	}
	page = slices.DeleteFunc(slices.Clone(page), func(original *Original) bool { return claimed[original.FileID] })
	if len(page) == 0 {
		return nil
	}
	return m.claim(ctx, store, page, func(original *Original, item *MatchCandidate) {
		if logger != nil {
			logger.WithFields(logrus.Fields{"file_id": original.FileID, "path": item.Path, "matched_by": m.name}).Debug("matched original")
		}
	})
}
