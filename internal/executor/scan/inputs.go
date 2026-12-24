package scan

import (
	"context"
	"fmt"
	"sort"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *runner) prepareInputs(ctx context.Context, config *Config) error {
	// Frozen Preview selections are read again but never admitted or expanded from mutable Library state.
	if config.IndexedInput {
		r.locations = []int64{0}
		if config.Spec.SignaturePolicy == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ {
			if err := r.db.WithContext(ctx).Model(&Entry{}).Where("published = ?", false).Update("observed_unread", true).Error; err != nil {
				return err
			}
		}
		return nil
	}
	r.scopes, r.locations, r.sources, r.recorded = nil, nil, make(map[int64]*library.Location), make(map[int64]*library.OriginalPaths)
	if err := r.db.WithContext(ctx).Where("1 = 1").Delete(&Entry{}).Error; err != nil {
		return err
	}
	r.resetCounts()
	// A Media Scan observes its whole medium as one scope.
	if config.Spec.GetTarget() != nil {
		r.locations = []int64{0}
		return nil
	}
	// Collapse overlapping Location roots before traversal; Library roots retain their own scope.
	var logical []*entity.FileSelection
	physical := make(map[int64][]string)
	for _, selection := range config.Spec.Selections {
		if local := selection.GetLocation(); local != nil {
			physical[local.LocationId] = append(physical[local.LocationId], local.Path)
			continue
		}
		logical = append(logical, selection)
	}
	locations := make([]int64, 0, len(physical))
	for id := range physical {
		locations = append(locations, id)
	}
	sort.Slice(locations, func(i, j int) bool { return locations[i] < locations[j] })
	for _, id := range locations {
		for _, scope := range analysisScopes(physical[id]) {
			scope.LocationID = id
			r.scopes = append(r.scopes, scope)
		}
		local, err := r.openLocation(ctx, &Scope{LocationID: id})
		if err != nil {
			return err
		}
		if err := local.enumerate(ctx, config.Spec.SignaturePolicy); err != nil {
			return err
		}
	}

	// Expand each logical selection once, writing its observations into the same bounded manifest.
	if err := r.prepareLogicalInputs(ctx, logical, config.Spec.SignaturePolicy); err != nil {
		return err
	}

	// Complete every selected range, including empty ranges, before content or Library publication.
	for _, id := range r.locations {
		local := &locationStage{runner: r, source: r.sources[id]}
		if err := local.reconcile(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) prepareLogicalInputs(ctx context.Context, selections []*entity.FileSelection, policy entity.ScanSignaturePolicy) error {
	return r.exe.Lib().WalkOriginalSelectionBatches(ctx, selections, func(files []*library.File, _ []string) error {
		// Validate every selected original, even when a physical root already observed its path.
		ids := make([]int64, 0, len(files))
		for _, file := range files {
			ids = append(ids, file.ID)
		}
		facts, err := r.exe.Lib().ReadFileFacts(ctx, ids, false, false)
		if err != nil {
			return err
		}
		batches := make(map[int64][]*Entry)
		originals := make(map[int64]map[string]*library.FileLocation)
		var locations []int64
		for _, file := range files {
			// As in Archive, a selected File without an original association has nothing to read.
			original := facts[file.ID].Original
			if original == nil {
				continue
			}
			local, err := r.openLocation(ctx, &Scope{LocationID: original.LocationID})
			if err != nil {
				return err
			}
			if local.explicitScope(original.Path) != nil {
				continue
			}
			if originals[original.LocationID] == nil {
				originals[original.LocationID] = make(map[string]*library.FileLocation)
				locations = append(locations, original.LocationID)
			}
			originals[original.LocationID][original.Path] = original
			row, err := local.observeOriginal(original, policy)
			if err != nil {
				return err
			}
			if row == nil {
				continue
			}
			batches[original.LocationID] = append(batches[original.LocationID], row)
			if len(batches[original.LocationID]) == batchSize {
				if err := local.saveObservations(ctx, batches[original.LocationID], originals[original.LocationID], policy); err != nil {
					return err
				}
				batches[original.LocationID] = batches[original.LocationID][:0]
			}
		}

		// Reuse the original facts just read; physical and logical inputs share enrichment and writes.
		for _, id := range locations {
			local := &locationStage{runner: r, source: r.sources[id]}
			if err := local.saveObservations(ctx, batches[id], originals[id], policy); err != nil {
				return err
			}
		}
		return nil
	})
}

// observeOriginal observes the original of one selected File, or returns nothing for one that Ignore excludes.
// An original that is missing, is no ordinary file or cannot be inspected becomes an entry with that finding,
// like one whose content cannot be read, and leaves the rest of the selection alone.
func (s *locationStage) observeOriginal(original *library.FileLocation, policy entity.ScanSignaturePolicy) (*Entry, error) {
	if s.source.Ignored(original.Path, false) {
		return nil, nil
	}
	_, info, err := s.exe.CheckPreparedLocationPath(s.source, s.source.RootPath, original.Path)
	switch {
	case err != nil:
	case library.IsLocationTrashPath(original.Path):
		err = fmt.Errorf("Trash content cannot be selected for Scan")
	case !info.Mode().IsRegular():
		err = fmt.Errorf("original is not an ordinary file")
	default:
		var row *Entry
		if row, err = s.observation(original.Path, info, policy); err == nil {
			return row, nil
		}
	}

	// Nothing was observed, so the entry states only which original it is and what went wrong.
	row := &Entry{LocationID: s.source.ID, Path: original.Path, MatchedFileID: original.FileID,
		MatchedDetail: &entity.ScanMatchedDetail{Prior: original.Observation()}}
	return row, s.recordFileFailure(row, err)
}

// IndexedSource supplies an immutable content selection owned by a parent workflow.
type IndexedSource func(context.Context, func(string, *entity.ExpectedFile) error) error

func CreateIndexed(ctx context.Context, exe *executor.Executor, priority int64, spec *entity.ScanJobSpec, source IndexedSource) (*executor.Job, error) {
	// Companion scans share the runner and manifest, without rescanning or admitting their parent's inputs.
	// The parent validated the Preview policy and supplies complete archived content facts.
	if exe.Previews() == nil {
		return nil, fmt.Errorf("Preview module is not configured")
	}
	if err := exe.Previews().CheckGeneration(ctx); err != nil {
		return nil, err
	}
	spec = proto.Clone(spec).(*entity.ScanJobSpec)
	spec.ResultPolicy = entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY
	previewSettings, err := freezePreviewSettings(ctx, exe)
	if err != nil {
		return nil, err
	}
	return exe.CreateJob(ctx, entity.JobKind_JOB_KIND_SCAN, priority, func(db *gorm.DB) error {
		if err := prepareSchema(db); err != nil {
			return err
		}
		if err := db.Create(&Config{ID: 1, Spec: spec, IndexedInput: true, PreviewJobSettings: previewSettings}).Error; err != nil {
			return err
		}
		return source(ctx, func(filename string, expected *entity.ExpectedFile) error {
			if !exe.Previews().Supports(filename, previewSettings) {
				return nil
			}
			// The observation starts from the archived facts, which are also what the read is compared with.
			return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&Entry{Path: filename, MatchedChange: entity.ScanChange_SCAN_CHANGE_UNCHANGED,
				ObservedSize: expected.SizeBytes, ObservedSignature: expected.Signature,
				ObservedUnread: spec.SignaturePolicy != entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY,
				ObservedDetail: &entity.ScanObservedDetail{Mode: expected.Mode, MtimeNs: expected.MtimeNs, SourcePath: filename},
				MatchedFileID:  expected.FileId,
				MatchedDetail: &entity.ScanMatchedDetail{Prior: &entity.ObservedEntry{SizeBytes: expected.SizeBytes, Mode: expected.Mode,
					MtimeNs: expected.MtimeNs, Signature: expected.Signature}}}).Error
		})
	})
}

type locationStage struct {
	*runner
	source *library.Location
}

func (r *runner) openLocation(ctx context.Context, scope *Scope) (*locationStage, error) {
	// All selected paths share one admitted Location and its recorded attempt.
	if source := r.sources[scope.LocationID]; source != nil {
		return &locationStage{runner: r, source: source}, nil
	}
	source, err := r.exe.Lib().GetLocationForJob(ctx, scope.LocationID)
	if err != nil {
		return nil, err
	}
	if _, err := r.exe.CheckLocation(source); err != nil {
		return nil, err
	}
	r.sources[source.ID], r.recorded[source.ID] = source, r.exe.Lib().OriginalPaths(source.ID)
	r.locations = append(r.locations, source.ID)
	return &locationStage{runner: r, source: source}, nil
}
