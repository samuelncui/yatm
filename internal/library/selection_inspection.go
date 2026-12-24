package library

import (
	"context"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

// InspectSelection reports complete metadata totals and unavailable inputs without filesystem I/O.
func (l *Library) InspectSelection(ctx context.Context, request *entity.SelectionInspection) (*entity.SelectionInspectionResult, error) {
	// Bound explicit inputs; all descendants are traversed in existing ordered pages.
	if request == nil || len(request.Selections)+len(request.FileVersionIds) == 0 || len(request.Selections)+len(request.FileVersionIds) > 1000 {
		return nil, fmt.Errorf("inspect between 1 and 1000 selection roots or versions")
	}
	if !request.Restore && len(request.FileVersionIds) != 0 {
		return nil, fmt.Errorf("explicit versions require a Restore selection")
	}
	if !request.Restore && (request.VersionPolicy != nil || request.SkipUnmatchedVersions) {
		return nil, fmt.Errorf("version policy requires a Restore selection")
	}
	if request.Restore && request.TargetMediaCount != nil {
		return nil, fmt.Errorf("target Media count requires an Archive selection")
	}
	if err := ValidateRestoreVersionSelection(request.VersionPolicy, request.SkipUnmatchedVersions); err != nil {
		return nil, err
	}

	// Freezing selections rewrites them; inspect a copy instead of the caller's request.
	request = proto.Clone(request).(*entity.SelectionInspection)

	// Totals read the live catalog; the service has one operator.
	reply := &entity.SelectionInspectionResult{Selections: request.Selections}
	if request.TargetMediaCount != nil {
		reply.SkippedTargetReachedCount = new(int64)
	}
	err := func(tx *gorm.DB) error {
		// Restore estimates include outputs excluded by the selected destination's Ignore rules.
		view := l.transactionView(tx)
		var destination *Location
		if request.Destination != nil {
			if !request.Restore || request.Destination.LocationId <= 0 {
				return fmt.Errorf("Restore destination requires a valid Location and Restore selection")
			}
			if request.Destination.Path != "" {
				if err := entity.ValidateRelativePath(request.Destination.Path); err != nil {
					return err
				}
			}
			location, err := view.GetLocation(ctx, request.Destination.LocationId)
			if err != nil {
				return err
			}
			destination = location
		}

		// Resolve visibility before expanding any selected root.
		if len(request.Selections) > 0 {
			if err := view.FreezeSelections(ctx, request.Selections); err != nil {
				return err
			}
		}

		// Aggregate full counts without retaining expanded paths or content-check statistics.
		add := func(name string, size int64) error {
			// Unknown size is distinct from a known empty file.
			if reply.FileCount == math.MaxInt64 || size > math.MaxInt64-reply.TotalBytes {
				return fmt.Errorf("selection totals exceed the supported range")
			}
			reply.FileCount++
			if size < 0 {
				reply.UnknownSizeFileCount++
			} else {
				reply.TotalBytes += size
			}

			// Output paths are used only to report Restore association exclusions.
			if destination != nil && destination.Ignored(path.Join(request.Destination.Path, strings.TrimPrefix(name, "/")), false) {
				reply.IgnoredOutputCount++
			}
			return nil
		}
		// Count the selected versions without a copy that Restore may read, one page of contents at a time.
		var page [][]byte
		countMissing := func() error {
			found, err := view.contentHasCopy(ctx, page, func(db *gorm.DB) *gorm.DB {
				return db.Where("positions.health_status IN ?", RestoreCandidateHealth(request.AllowDamagedCopies))
			})
			if err != nil {
				return err
			}
			missing := slices.DeleteFunc(page, func(signature []byte) bool { return found[string(signature)] })
			reply.MissingCopyCount += int64(len(missing))

			page = page[:0]
			return nil
		}
		addVersion := func(version *FileVersion, name string) error {
			// Keep missing copies separate from an absent version or date-policy match.
			if err := add(name, version.Size); err != nil {
				return err
			}
			if !version.HasRestoreIntegrity() {
				reply.MissingCopyCount++
				return nil
			}
			if page = append(page, version.Signature); len(page) < batchSize {
				return nil
			}
			return countMissing()
		}

		// Resolve the same automatic policy and explicit overrides used by Restore indexing.
		if request.Restore {
			if err := view.WalkRestoreSelections(ctx, request.Selections, request.FileVersionIds, request.VersionPolicy,
				func(item *RestoreSelectionItem) error {
					if item.Direct {
						reply.ResolvedVersions = append(reply.ResolvedVersions, item.Resolution)
					}
					if item.Version == nil {
						// A File never saved is always left out; a missing policy match needs consent.
						if item.Resolution.Match == entity.RestoreVersionMatch_RESTORE_VERSION_MATCH_NO_SAVED_VERSION {
							reply.SkippedVersionCount++
							return nil
						}
						reply.UnmatchedVersionCount++
						if request.SkipUnmatchedVersions {
							reply.SkippedVersionCount++
						}
						return nil
					}
					return addVersion(item.Version, item.Path)
				}); err != nil {
				return err
			}
			return countMissing()
		}

		// Backup estimates retain original availability independently of saved-version policy.
		return view.WalkOriginalSelectionBatches(ctx, request.Selections, func(files []*File, targets []string) error {
			// Original availability means a recorded association, not a fresh filesystem check.
			ids := make([]int64, 0, len(files))
			for _, file := range files {
				ids = append(ids, file.ID)
			}
			facts, err := view.ReadFileFacts(ctx, ids, false, false)
			if err != nil {
				return err
			}
			for i, file := range files {
				original := facts[file.ID].Original
				if original == nil {
					reply.MissingOriginalCount++
					continue
				}
				if err := add(targets[i], original.Size); err != nil {
					return err
				}
			}
			if request.TargetMediaCount == nil {
				return nil
			}
			originals := make([]*FileLocation, 0, len(files))
			for _, file := range files {
				originals = append(originals, facts[file.ID].Original)
			}
			skipped, err := view.CountReachedContent(ctx, originals, *request.TargetMediaCount)
			*reply.SkippedTargetReachedCount += skipped
			return err
		})
	}(l.readDB().WithContext(ctx))
	return reply, err
}

// contentHasCopy reports which contents of a bounded page have a copy that condition admits.
func (l *Library) contentHasCopy(ctx context.Context, signatures [][]byte, condition func(*gorm.DB) *gorm.DB) (map[string]bool, error) {
	found := make(map[string]bool, len(signatures))
	if len(signatures) == 0 {
		return found, nil
	}
	var held [][]byte
	if err := l.readDB().WithContext(ctx).Model(ModelPosition).Scopes(condition).Distinct("positions.signature").
		Where("positions.signature IN ? AND positions.is_dir = ?", signatures, false).Pluck("positions.signature", &held).Error; err != nil {
		return nil, fmt.Errorf("find copies of selected content failed, %w", err)
	}
	for _, signature := range held {
		found[string(signature)] = true
	}
	return found, nil
}
