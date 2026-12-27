package executor

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor/observation"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

// AdmitLocationEntries admits a small explicit selection of live ordinary files through the same
// observation, matching and publication rules as a Location selection, without a global scan. It
// returns the File of each selected path, in request order.
func (e *Executor) AdmitLocationEntries(ctx context.Context, refs []*entity.LocationEntryRef) ([]int64, error) {
	// Reject invalid live batches before resolving any Location.
	if len(refs) == 0 || len(refs) > 1000 || refs[0] == nil {
		return nil, fmt.Errorf("admit between 1 and 1000 live files")
	}
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref == nil || ref.LocationId != refs[0].LocationId {
			return nil, library.ErrLocationConflict
		}
		if library.IsLocationTrashPath(ref.Path) {
			return nil, usertext.With(fmt.Errorf("Trash content cannot be added to Library"), "You cannot add items in the Trash to the Library. Move them out first.")
		}
		if seen[ref.Path] {
			return nil, fmt.Errorf("duplicate admission path %q", ref.Path)
		}
		seen[ref.Path] = true
	}

	// Observe each path once; gathering evidence performs no full-file reads.
	tracker := NewTracker()
	var location *library.Location
	items := make([]*observation.Item, 0, len(refs))
	for index, ref := range refs {
		current, _, info, err := e.ResolveLocationEntry(ctx, ref)
		if err != nil {
			return nil, err
		}
		location = current
		if !info.Mode().IsRegular() {
			return nil, usertext.With(fmt.Errorf("only ordinary files have Library associations"), "You can add only ordinary files to the Library. Select a file.")
		}
		item, err := selectedFileObservation(tracker, location, ref, info)
		if err != nil {
			return nil, err
		}
		item.ID = int64(index + 1)
		items = append(items, item)
	}
	if err := e.enrichSelectedFiles(ctx, e.lib.OriginalPaths(location.ID), items); err != nil {
		return nil, err
	}
	if err := e.MatchLocationObservations(ctx, location, observation.NewSliceStore(items), nil); err != nil {
		return nil, err
	}

	// Publication creates unmatched Files and moves relocated originals in one batch transaction. It
	// returns each allocated File ID through the entry it was given.
	ordered := append([]*observation.Item(nil), items...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	published := make(map[string]*library.ObservedEntry, len(ordered))
	if _, err := e.lib.PublishSelectedObservations(ctx, location.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		for _, item := range ordered {
			entry := item.Position()
			published[item.Path] = entry
			if err := yield(entry); err != nil {
				return err
			}
		}
		return nil
	}, nil); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, published[ref.Path].FileID)
	}
	return ids, nil
}

func cachedObservedContent(name string, size, mtimeNS int64) ([]byte, error) {
	// Disposable cache errors and facts outside the existing observation remain misses.
	cached, valid, _ := signature.ReadCached(name)
	if !valid || cached.Size != size || cached.MtimeNS != mtimeNS {
		return nil, nil
	}

	// Each observation owns its bytes; deriving a content identity still reports real errors.
	return entity.NewFileSignature(cached.SHA256[:], size)
}

func (e *Executor) absentAdmissionPath(location *library.Location, old *library.FileLocation) bool {
	// An inaccessible root or permissions failure is not evidence of a move.
	if old.LocationID != location.ID {
		return false
	}
	if _, _, err := e.CheckLocationPath(location, old.Path); !os.IsNotExist(err) {
		return false
	}
	_, _, err := e.CheckLocationPath(location, "")
	return err == nil
}

// signatureHash is the SHA-256 a version-1 signature names; nil for any other signature.
func signatureHash(signature []byte) []byte {
	hash, _ := entity.SignatureSHA256(signature)
	return hash
}
