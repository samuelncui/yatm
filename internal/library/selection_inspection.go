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

			// Restore falls back to the Media series of any copy on a member.
			members, err := view.contentHasCopy(ctx, missing, func(db *gorm.DB) *gorm.DB {
				return db.Joins("JOIN media ON media.id = positions.media_id").Where("media.series_id IS NOT NULL")
			})
			for _, signature := range missing {
				if members[string(signature)] {
					reply.SeriesCopyCount++
				}
			}
			page = page[:0]
			return err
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

		return view.inspectOriginals(ctx, request.Selections, request.TargetMediaCount, reply)
	}(l.readDB().WithContext(ctx))
	return reply, err
}

// inspectOriginals adds up the recorded originals of the Library Files that an Archive of the selections would take,
// without checking the filesystem, and those whose content at least target Media already hold. It selects the Files
// that WalkOriginalSelections yields: each one once, none in the Trash, and in the saved scope none without a version.
func (l *Library) inspectOriginals(ctx context.Context, selections []*entity.FileSelection, target *uint32, reply *entity.SelectionInspectionResult) error {
	if _, _, err := l.readSelectionRoots(ctx, selections, true); err != nil {
		return err
	}
	roots := make([]any, 0, 2*len(selections))
	for _, selection := range selections {
		if selection.GetLibrary() == nil {
			return fmt.Errorf("the originals of a Location are inspected in its live directory")
		}
		roots = append(roots, selection.GetLibrary().FileId, selection.Scope == entity.FileScope_FILE_SCOPE_SAVED)
	}

	const saved = "(NOT below.saved OR EXISTS (SELECT 1 FROM file_versions WHERE file_versions.file_id = files.id))"
	reached, arguments := "0", append(roots, entity.FileKind_FILE_KIND_DIRECTORY, TrashFileID, entity.FileKind_FILE_KIND_REGULAR, entity.FileKind_FILE_KIND_REGULAR)
	if target != nil {
		reached = `CASE WHEN LENGTH(original.signature) > 0 AND (SELECT COUNT(DISTINCT media_id) FROM positions
			WHERE positions.signature = original.signature AND is_dir = ? AND health_status IN ?) >= ? THEN 1 ELSE 0 END`
		arguments = append(arguments, false, RestoreCandidateHealth(false), *target)
	}
	var total struct{ Selected, Originals, Unknown, Bytes, Reached int64 }
	if err := l.readDB().WithContext(ctx).Raw(`WITH RECURSIVE roots(id, saved) AS (VALUES `+
		strings.TrimSuffix(strings.Repeat("(CAST(? AS bigint), CAST(? AS boolean)),", len(selections)), ",")+`),
		below(id, saved) AS (
			SELECT id, saved FROM roots
			UNION SELECT files.id, below.saved FROM files JOIN below ON files.parent_id = below.id WHERE files.kind = ? AND files.id <> ?
		),
		selected(id) AS (
			SELECT files.id FROM below JOIN files ON files.parent_id = below.id WHERE files.kind = ? AND `+saved+`
			UNION SELECT files.id FROM below JOIN files ON files.id = below.id WHERE files.kind = ? AND `+saved+`
		)
		SELECT COUNT(*) AS selected, COUNT(file_id) AS originals, COALESCE(SUM(CASE WHEN size < 0 THEN 1 ELSE 0 END), 0) AS unknown,
			COALESCE(SUM(CASE WHEN size > 0 THEN size ELSE 0 END), 0) AS bytes, COALESCE(SUM(reached), 0) AS reached
		FROM (SELECT original.file_id, original.size, `+reached+` AS reached
			FROM selected LEFT JOIN file_locations AS original ON original.file_id = selected.id) AS counted`, arguments...).Scan(&total).Error; err != nil {
		return fmt.Errorf("inspect selected originals failed, %w", err)
	}
	reply.FileCount, reply.MissingOriginalCount = total.Originals, total.Selected-total.Originals
	reply.UnknownSizeFileCount, reply.TotalBytes = total.Unknown, total.Bytes
	if target != nil {
		reply.SkippedTargetReachedCount = &total.Reached
	}
	return nil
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
