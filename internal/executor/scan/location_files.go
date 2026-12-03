package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/executor/observation"
	"github.com/samuelncui/yatm/internal/library"
	"gorm.io/gorm/clause"
)

// walk visits only managed ordinary files, retaining a bounded directory page at each depth.
func walk(ctx context.Context, exe *executor.Executor, source *library.Location, relative string, depth int, yield func(string, os.FileInfo) error) error {
	// Scan owns its directory-depth and Trash policy; enumeration and access belong to Executor.
	if err := ctx.Err(); err != nil {
		return err
	}
	if library.IsLocationTrashPath(relative) || source.IgnoreScope(relative).Ignored() {
		return nil
	}
	if depth > 256 {
		return fmt.Errorf("Location path exceeds 256 directory levels")
	}
	reader, err := exe.PrepareLocationDirectory(source, relative)
	if err != nil {
		return err
	}

	// Each physical directory is consumed once and leaves reuse its metadata observation.
	return reader.ReadEntries(ctx, func(entries []os.DirEntry) error {
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if relative != "" {
				name = relative + "/" + name
			}
			if err := entity.ValidateRelativePath(name); err != nil {
				return fmt.Errorf("invalid Location entry %q, %w", name, err)
			}
			if library.IsLocationTrashPath(name) || reader.Excluded(entry) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("inspect online file %q failed, %w", name, err)
			}
			if info.IsDir() {
				if err := walk(ctx, exe, source, name, depth+1, yield); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if err := yield(name, info); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *locationStage) enumerate(ctx context.Context, policy entity.ScanSignaturePolicy) error {
	// Physical roots are collapsed before traversal and share one bounded enrichment buffer.
	batch := make([]*Entry, 0, batchSize)
	flush := func() error {
		if err := s.saveObservations(ctx, batch, nil, policy); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	for _, scope := range s.scopes {
		if scope.LocationID != s.source.ID {
			continue
		}
		if err := walkSelection(ctx, s.exe, s.source, scope.Path, func(name string, info os.FileInfo) error {
			row, err := s.observation(name, info, policy)
			if err != nil {
				return err
			}
			batch = append(batch, row)
			if len(batch) == batchSize {
				return flush()
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return flush()
}

func (s *locationStage) observation(name string, info os.FileInfo, policy entity.ScanSignaturePolicy) (*Entry, error) {
	facts, err := executor.InspectLocationFacts(info)
	if err != nil {
		return nil, fmt.Errorf("inspect Location entry %q failed, %w", name, err)
	}
	full := filepath.Join(s.source.RootPath, filepath.FromSlash(name))
	return &Entry{LocationID: s.source.ID, Path: name,
		MatchedChange: entity.ScanChange_SCAN_CHANGE_ADDED, ObservedUnread: policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY,
		ObservedSize: facts.SizeBytes, ObservedNative: observation.FromKeys(s.tracker.Observe(full, info)),
		ObservedDetail: &entity.ScanObservedDetail{Mode: facts.Mode, MtimeNs: facts.MtimeNs, SourcePath: full}}, nil
}

func (s *locationStage) saveObservations(ctx context.Context, rows []*Entry, originals map[string]*library.FileLocation, policy entity.ScanSignaturePolicy) error {
	if len(rows) == 0 {
		return nil
	}

	// Logical leaves already carry their originals; physical observations batch-read only missing facts.
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		if _, ok := originals[row.Path]; !ok {
			paths = append(paths, row.Path)
		}
	}
	found, err := s.exe.Lib().ReadFileOriginalsAt(ctx, s.source.ID, paths)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		if old := originals[row.Path]; old != nil {
			found[row.Path] = old
		}
		if old := found[row.Path]; old != nil {
			ids = append(ids, old.FileID)
		}
	}
	keys, err := s.exe.Lib().ReadFileTrackingKeys(ctx, ids)
	if err != nil {
		return err
	}

	// Cache-only reuse and native evidence follow the same policy for every selection source.
	for _, row := range rows {
		if policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ {
			cached, valid, err := reusableSignature(row.ObservedDetail.GetSourcePath())
			if err != nil {
				// A file whose cache cannot be read is unreadable for this Scan, like a failed content read.
				if err := s.recordFileFailure(row, err); err != nil {
					return err
				}
			} else if describesRow(row, cached, valid) {
				applyHash(row, cached.SHA256[:])
			}
		}
		old := found[row.Path]
		if old == nil {
			continue
		}
		// Exact path continuity wins before every relocation rule; the batched lookup already resolved it.
		row.MatchedFileID = old.FileID
		row.matched().Prior, row.MatchedChange = old.Observation(), entity.ScanChange_SCAN_CHANGE_CHANGED
		unchanged := row.ObservedSize == old.Size && row.ObservedDetail.GetMode() == old.Mode && row.ObservedDetail.GetMtimeNs() == old.MtimeNS &&
			!library.NativeReplaced(keys[old.FileID], row.ObservedNative.Keys())
		if unchanged && policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ {
			row.MatchedChange = entity.ScanChange_SCAN_CHANGE_UNCHANGED
			if len(signatureHash(old.Signature)) == 32 && len(row.ObservedSignature) == 0 {
				row.ObservedSignature, row.ObservedUnread = old.Signature, false
			}
		}
		if len(signatureHash(row.ObservedSignature)) == 32 {
			applyHash(row, signatureHash(row.ObservedSignature))
		}
	}

	if policy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ {
		if err := s.reuseRelocatedContent(ctx, rows); err != nil {
			return err
		}
	}

	// Physical roots are collapsed and visited once, so only logical leaves can repeat a path the
	// manifest already holds or that appears earlier in the same batch.
	present := make(map[string]bool, len(rows))
	if originals != nil {
		names := make([]string, 0, len(rows))
		for _, row := range rows {
			names = append(names, row.Path)
		}
		var existing []string
		if err := s.db.WithContext(ctx).Model(&Entry{}).Where("location_id = ? AND path IN ?", s.source.ID, names).
			Pluck("path", &existing).Error; err != nil {
			return err
		}
		for _, name := range existing {
			present[name] = true
		}
	}
	var added executor.Counts
	inserted := make([]*Entry, 0, len(rows))
	for _, row := range rows {
		if present[row.Path] {
			continue
		}
		present[row.Path] = true
		added.Files, added.Bytes = added.Files+1, added.Bytes+row.ObservedSize
		inserted = append(inserted, row)
	}

	// The existing Location/path key owns overlap removal; no second selection table is needed.
	if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, batchSize).Error; err != nil {
		return err
	}
	s.advanceCounts(added)
	// Results are read after the insert, whose save hook settles the default change and finding.
	s.advanceResults(addedResults(inserted))
	return nil
}

func (s *locationStage) reconcile(ctx context.Context) error {
	// Logical leaves establish only observed membership; absence belongs to explicit physical ranges.
	for _, scope := range s.scopes {
		if scope.LocationID != s.source.ID {
			continue
		}
		if scope.Path != "" {
			old, err := s.exe.Lib().ReadFileOriginalsAt(ctx, s.source.ID, []string{scope.Path})
			if err != nil {
				return err
			}
			if row := old[scope.Path]; row != nil {
				if err := s.recordAbsent(ctx, scope, []*library.FileLocation{row}); err != nil {
					return err
				}
			}
		}

		// Seek directly to each descendant prefix and stop on the first page beyond its range.
		prefix := ""
		if scope.Path != "" {
			prefix = scope.Path + "/"
		}
		after := prefix
		for {
			rows, err := s.exe.Lib().LocationOriginalsPage(ctx, s.source.ID, after, batchSize)
			if err != nil {
				return err
			}
			end := len(rows)
			for i, row := range rows {
				if !strings.HasPrefix(row.Path, prefix) {
					end = i
					break
				}
			}
			if err := s.recordAbsent(ctx, scope, rows[:end]); err != nil {
				return err
			}
			if end < len(rows) || len(rows) < batchSize {
				break
			}
			after = rows[len(rows)-1].Path
		}
	}
	return nil
}

func (s *locationStage) recordAbsent(ctx context.Context, scope *Scope, rows []*library.FileLocation) error {
	// Ignore and administrator exclusions never establish an absent original.
	paths := make([]string, 0, len(rows))
	absent := make(map[string]*library.FileLocation, len(rows))
	for _, row := range rows {
		if library.IsLocationTrashPath(row.Path) || s.exe.LocationExcluded(s.source, row.Path, false) {
			continue
		}
		paths = append(paths, row.Path)
		absent[row.Path] = row
	}
	if len(paths) == 0 {
		return nil
	}
	var present []string
	if err := s.db.WithContext(ctx).Model(&Entry{}).Where("location_id = ? AND path IN ?", s.source.ID, paths).
		Pluck("path", &present).Error; err != nil {
		return err
	}
	for _, name := range present {
		delete(absent, name)
	}

	// Write only missing paths, in a single bounded batch; positive observations were enriched once.
	entries := make([]*Entry, 0, len(absent))
	for _, name := range paths {
		row := absent[name]
		if row == nil {
			continue
		}
		entries = append(entries, &Entry{LocationID: s.source.ID, Path: row.Path,
			MatchedChange: entity.ScanChange_SCAN_CHANGE_REMOVED, MatchedDetail: &entity.ScanMatchedDetail{Prior: row.Observation()}})
	}
	if err := s.saveEntries(ctx, entries); err != nil {
		return err
	}
	s.advanceResults(addedResults(entries))
	return nil
}

func (s *locationStage) explicitScope(name string) *Scope {
	for _, scope := range s.scopes {
		if scope.LocationID == s.source.ID && (scope.Path == "" || scope.Path == name || strings.HasPrefix(name, scope.Path+"/")) {
			return scope
		}
	}
	return nil
}

// walkSelection resolves selected paths under one Location, applying Ignore to files and directories.
func walkSelection(ctx context.Context, exe *executor.Executor, source *library.Location, selected string, yield func(string, os.FileInfo) error) error {
	// openLocation admitted the Location once; the path guard rejects symlink ancestors and paths outside its root.
	if library.IsLocationTrashPath(selected) {
		return fmt.Errorf("Trash content cannot be selected for Scan")
	}
	if selected == "" {
		return walk(ctx, exe, source, "", 0, yield)
	}
	_, info, err := exe.CheckPreparedLocationPath(source, source.RootPath, selected)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("analysis path contains a symbolic link: %q", selected)
	}
	if info.IsDir() {
		return walk(ctx, exe, source, selected, 0, yield)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("analysis selection %q is not an ordinary file or directory", selected)
	}

	// The Executor enforces administrator boundaries; Location Ignore excludes the named file.
	if exe.LocationExcluded(source, selected, false) {
		return nil
	}
	return yield(selected, info)
}

func analysisScopes(paths []string) []*Scope {
	// Explicit overlapping roots collapse before traversal; at most the requested roots stay in memory.
	if len(paths) == 0 {
		return []*Scope{{}}
	}
	values := append([]string{}, paths...)
	sort.Strings(values)
	var result []*Scope
	for _, value := range values {
		covered := false
		for _, scope := range result {
			previous := scope.Path
			if previous == "" || value == previous || strings.HasPrefix(value, previous+"/") {
				covered = true
				break
			}
		}
		if !covered {
			result = append(result, &Scope{Path: value})
		}
	}
	return result
}

// reuseRelocatedContent gives an unmatched observation the recorded hash of the original its native
// identity names when size, mode and mtime agree, so a rename or move is not read again. Matching
// later assigns the identity through the equal signature.
func (s *locationStage) reuseRelocatedContent(ctx context.Context, rows []*Entry) error {
	var pending []*Entry
	var keys []*library.FileTrackingKey
	for _, row := range rows {
		if row.MatchedFileID == 0 && len(row.ObservedSignature) == 0 && len(row.ObservedNative.Key) != 0 {
			pending = append(pending, row)
			keys = append(keys, row.ObservedNative.Keys()...)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	var ids []int64
	for cursor := int64(0); ; {
		page, err := s.exe.Lib().NativeCandidates(ctx, s.source.ID, keys, cursor, batchSize)
		if err != nil {
			return err
		}
		for _, key := range page {
			ids = append(ids, key.FileID)
		}
		if len(page) < batchSize {
			break
		}
		cursor = page[len(page)-1].FileID
	}
	if len(ids) == 0 {
		return nil
	}
	candidates, err := s.exe.Lib().MatchingCandidates(ctx, ids)
	if err != nil {
		return err
	}
	for _, row := range pending {
		observed := row.ObservedNative.Keys()[0]
		for _, candidate := range candidates {
			old := candidate.Original
			if old == nil || len(signatureHash(old.Signature)) != 32 || old.Size != row.ObservedSize || old.Mode != row.ObservedDetail.GetMode() || old.MtimeNS != row.ObservedDetail.GetMtimeNs() {
				continue
			}
			if !slices.ContainsFunc(candidate.Tracking, observed.Equal) {
				continue
			}
			row.ObservedSignature, row.ObservedUnread = old.Signature, false
			break
		}
	}
	return nil
}

func applyHash(item *Item, hash []byte) {
	recordHash(item, hash)
	if item.MatchedDetail.GetPrior() == nil {
		return
	}
	item.MatchedChange = originalChange(item)
}
