package files

import (
	"context"
	"errors"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// ErrKeepNotMember reports a Keep request whose selected copy is not in the group.
var ErrKeepNotMember = errors.New("survivor is not a group member")

// keepMember stages validated physical identities without retaining a large group in memory.
type keepMember struct {
	FileID     int64                    `gorm:"primaryKey;autoIncrement:false"`
	LocationID int64                    `gorm:"index"`
	Reference  *entity.LocationEntryRef `gorm:"serializer:json"`
}

// KeepIdentical keeps one Location copy of an Identical group and moves the others to their
// Locations' Trash in bounded batches scoped to the group's Locations.
func KeepIdentical(exe *executor.Executor, scope library.IdenticalScope, seed int64, req *entity.KeepIdenticalRequest, stream ResultStream) error {
	ids := make([]int64, 0, len(scope.Roots))
	for _, root := range scope.Roots {
		ids = append(ids, root.LocationID)
	}
	return WithLocationRemovals(exe, ids, func(removals *LocationRemovals) error {
		return keepAdmitted(exe, req, scope, seed, removals, stream)
	})
}

func keepAdmitted(exe *executor.Executor, req *entity.KeepIdenticalRequest, scope library.IdenticalScope, seed int64, removals *LocationRemovals, stream ResultStream) error {
	// Validate the complete authoritative snapshot before any physical work starts.
	ctx := stream.Context()
	snapshot, err := exe.Lib().OpenIdenticalComponent(ctx, scope, seed)
	if err != nil {
		return err
	}
	defer func() {
		// Result cleanup cannot change already accepted file-operation outcomes.
		if err := snapshot.Close(); err != nil {
			logrus.WithContext(ctx).WithError(err).Warn("clean up identical result failed")
		}
	}()
	group, err := snapshot.CurrentGroup(req.GroupId, req.Fingerprint)
	if err != nil {
		return err
	}

	// The observed copies share the snapshot's disposable database, never Library backup or Job recovery.
	stage, err := snapshot.Stage(&keepMember{})
	if err != nil {
		return err
	}
	stage = stage.WithContext(ctx)
	summary := &entity.FileOperationSummary{TotalItemCount: group.Count - 1, UnprocessedCount: group.Count - 1, Dryrun: req.GetDryrun()}
	found := false
	err = snapshot.WalkMembers(group.ID, func(members []library.IdenticalMember) error {
		ids := make([]int64, 0, len(members))
		for _, member := range members {
			ids = append(ids, member.FileID)
		}
		facts, err := exe.Lib().ReadFileFacts(ctx, ids, true, true)
		if err != nil {
			return err
		}
		observations, err := exe.ObserveFileRows(ctx, facts)
		if err != nil {
			return err
		}
		rows := make([]keepMember, 0, len(members))
		for _, member := range members {
			observation := observations[member.FileID]
			if observation == nil || !observation.Valid || observation.Entry == nil {
				return usertext.With(fmt.Errorf("group member %d is unavailable or changed: %w", member.FileID, library.ErrLocationConflict), "A file in this group changed or is not available. Find identical files again.")
			}
			ref := observation.Entry.Reference
			if ref.LocationId == req.Keep.GetLocation().LocationId && ref.Path == req.Keep.GetLocation().Path {
				found = true
				continue
			}
			rows = append(rows, keepMember{FileID: member.FileID, LocationID: ref.LocationId, Reference: ref})
			summary.TotalBytes += ref.Facts.SizeBytes
		}
		if len(rows) == 0 {
			return nil
		}
		return stage.Create(&rows).Error
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrKeepNotMember
	}
	if err := stream.Send(&entity.FileOperationResult{Summary: summary}); err != nil {
		return err
	}

	// A dry run reports the copies this keep would remove and stops before any removal.
	if req.GetDryrun() {
		return reportKeepPlan(ctx, stage, summary, stream)
	}

	// Remove each Location's copies in bounded batches under the same source gates and aggregate their outcomes.
	var afterLocation, afterFile int64
	for {
		rows, err := keepPage(stage, afterLocation, afterFile)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		end := 1
		for end < len(rows) && rows[end].LocationID == rows[0].LocationID {
			end++
		}
		rows = rows[:end]
		refs := make([]*entity.LocationEntryRef, 0, len(rows))
		for _, row := range rows {
			refs = append(refs, row.Reference)
		}
		emitted := 0
		if err := removals.RemoveFiles(ctx, refs, func(index int, entry *entity.FileOperationEntry) error {
			emitted++
			entry.FileId = &rows[index].FileID
			return sendKeepEntry(stream, summary, entry)
		}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A preflight failure has no outcomes; after emitted outcomes never replay any mutation.
			if emitted != 0 {
				return err
			}
			for _, row := range rows {
				if sendErr := sendKeepEntry(stream, summary, &entity.FileOperationEntry{FileId: &row.FileID, SourcePath: row.Reference.Path, SizeBytes: row.Reference.Facts.SizeBytes, Outcome: entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_FAILED, Error: usertext.Describe(err)}); sendErr != nil {
					return sendErr
				}
			}
		}
		last := rows[len(rows)-1]
		afterLocation, afterFile = last.LocationID, last.FileID
	}
	summary.Completed = true
	return stream.Send(&entity.FileOperationResult{Summary: summary})
}

// reportKeepPlan streams the staged non-survivor copies as a report, never as removed entries.
func reportKeepPlan(ctx context.Context, stage *gorm.DB, summary *entity.FileOperationSummary, stream ResultStream) error {
	var afterLocation, afterFile int64
	for {
		rows, err := keepPage(stage, afterLocation, afterFile)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			entry := &entity.FileOperationEntry{FileId: &row.FileID, SourcePath: row.Reference.GetPath(),
				SizeBytes: row.Reference.GetFacts().GetSizeBytes(), Outcome: entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_UNPROCESSED}
			if err := stream.Send(&entity.FileOperationResult{Entry: entry, Summary: summary}); err != nil {
				return err
			}
		}
		last := rows[len(rows)-1]
		afterLocation, afterFile = last.LocationID, last.FileID
	}
	summary.Completed = true
	return stream.Send(&entity.FileOperationResult{Summary: summary})
}

// keepPage reads staged copies in (Location, File) keyset order.
func keepPage(stage *gorm.DB, afterLocation, afterFile int64) ([]keepMember, error) {
	var rows []keepMember
	err := stage.Where("(location_id, file_id) > (?, ?)", afterLocation, afterFile).
		Order("location_id, file_id").Limit(256).Find(&rows).Error
	return rows, err
}

// sendKeepEntry counts one copy's outcome in the multi-Location summary and reports both.
func sendKeepEntry(stream ResultStream, summary *entity.FileOperationSummary, entry *entity.FileOperationEntry) error {
	switch entry.Outcome {
	case entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_SUCCEEDED:
		summary.SucceededCount++
		summary.UnprocessedCount--
	case entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_FAILED:
		summary.FailedCount++
		summary.UnprocessedCount--
	case entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_PUBLICATION_PENDING:
		summary.PublicationPendingCount++
		summary.UnprocessedCount--
	}
	return stream.Send(&entity.FileOperationResult{Entry: entry, Summary: summary})
}
