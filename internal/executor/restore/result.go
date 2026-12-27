package restore

import (
	"context"
	"errors"
	"fmt"
	"path"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// finishedOutput is a verified output that gets its result.
type finishedOutput struct {
	copy      *copyCandidate
	signature []byte
	size      int64
	damaged   bool

	// result and publication are what observeOutput found; the publication is nil for a destination that
	// is no Location.
	result      *library.RestoreResult
	publication *library.RestorePublication
}

// completeOutputs gives outputs their results, in one commit of the Library and then one of the Job, since
// each Library commit waits for the disk. An output that cannot be published fails alone: its reason is
// recorded, it waits for a later operation, and refused holds its error. An unavailable destination, Library
// or Job database ends the attempt with err; what the Library took before that gets its result.
func (a *jobRestoreRunner) completeOutputs(ctx context.Context, outputs []*finishedOutput) (refused []error, err error) {
	// Everything the publication needs is known before the Library is written.
	var location *library.Location
	if id := a.destination.GetLocationId(); id != 0 {
		if location, err = a.exe.Lib().GetLocation(ctx, id); err != nil {
			return nil, err
		}
	}
	destination, err := a.exe.OpenRestoreOutputs(ctx, a.destination)
	if err != nil {
		return nil, err
	}
	refuse := func(output *finishedOutput, err error) error {
		err = fmt.Errorf("publish Restore output failed, path=%q, %w", output.copy.TargetPath, err)
		refused = append(refused, err)
		return a.recordItemFailure(ctx, output.copy, err)
	}

	// Describe the outputs that are there. An unsafe path stops the attempt.
	observed := make([]*finishedOutput, 0, len(outputs))
	var stopped error
	for _, output := range outputs {
		err := a.observeOutput(ctx, destination, location, output)
		if err == nil {
			observed = append(observed, output)
			continue
		}
		if !errors.Is(err, executor.ErrAccessExcluded) {
			err = refuse(output, err)
		}
		if err != nil {
			stopped = err
			break
		}
	}

	published, err := a.publishOutputs(ctx, observed, refuse)
	return refused, errors.Join(a.checkpointResults(ctx, published), err, stopped)
}

// publishOutputs publishes observed outputs and returns those the Library took. It hands each one that the
// Library refuses to refuse and publishes the others without it; any other error ends the publication.
func (a *jobRestoreRunner) publishOutputs(
	ctx context.Context, outputs []*finishedOutput, refuse func(*finishedOutput, error) error,
) ([]*finishedOutput, error) {
	if a.destination.GetLocationId() == 0 || len(outputs) == 0 {
		return outputs, nil
	}
	publications := make([]*library.RestorePublication, len(outputs))
	for index, output := range outputs {
		publications[index] = output.publication
	}
	results, err := a.exe.Lib().PublishRestore(ctx, publications...)
	if err == nil {
		for index, output := range outputs {
			output.result = results[index]
		}
		return outputs, nil
	}
	if !errors.Is(err, library.ErrRestoreRefused) {
		return nil, err
	}
	if len(outputs) == 1 {
		return nil, refuse(outputs[0], err)
	}

	// The refusal of one took all of them back, so publish them one by one.
	published := make([]*finishedOutput, 0, len(outputs))
	for index := range outputs {
		taken, err := a.publishOutputs(ctx, outputs[index:index+1], refuse)
		published = append(published, taken...)
		if err != nil {
			return published, err
		}
	}
	return published, nil
}

// observeOutput restores an output's metadata and describes it for the Library. location is the
// destination's, nil without one.
func (a *jobRestoreRunner) observeOutput(
	ctx context.Context, destination *executor.RestoreOutputs, location *library.Location, output *finishedOutput,
) error {
	// The same verified final file supplies restore metadata and the new original observation.
	copy := output.copy
	full, err := destination.Path(copy.TargetPath)
	if err != nil {
		return err
	}
	if !output.damaged && copy.FileVersionID != 0 {
		leftOut, err := a.restoreMetadata(copy.TargetPath, copy.Mode, copy.MtimeNS)
		if err != nil {
			return err
		}
		if leftOut {
			a.logger.WithContext(ctx).Infof("restore left out the setuid or setgid bit of the saved version, path=%q", copy.TargetPath)
		}
	}
	info, err := executor.Lstat(full)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return usertext.With(fmt.Errorf("Restore output is not an ordinary file: %q", copy.TargetPath), "%q at the destination is not a regular file. Move it, and load the same Media again.", copy.TargetPath)
	}
	facts, err := executor.InspectLocationFacts(info)
	if err != nil {
		return err
	}
	output.result = &library.RestoreResult{SourceFileID: copy.FileID, SourceVersionID: copy.FileVersionID, LocationID: a.destination.GetLocationId(),
		Path:      path.Join(a.destination.GetPath(), copy.TargetPath),
		Signature: copy.Signature, ExpectedSize: copy.Size, ActualSignature: output.signature, ActualSize: output.size}
	if output.damaged {
		output.result.Outcome = library.RestoreDamaged
	}
	if location == nil {
		return nil
	}

	// Ignore suppresses indexing, not recovery; ignored and damaged bytes remain restore-only outputs.
	selected := copy.file
	output.publication = &library.RestorePublication{Result: *output.result, Reconnect: selected.Selected.GetReconnect(),
		ParentID: selected.Selected.GetParentId(), Name: selected.Selected.GetName(),
		Version: &library.FileVersion{ID: copy.FileVersionID, FileID: copy.FileID, Signature: copy.Signature,
			Size: copy.Size, Mode: copy.Mode, MtimeNS: copy.MtimeNS, LastArchivedAtNS: selected.LastArchivedAtNS},
		Original: &library.FileLocation{Size: output.size, Mode: facts.Mode, MtimeNS: facts.MtimeNs, Signature: output.signature}}
	if !output.damaged && !location.Ignored(output.result.Path, false) {
		output.publication.Tracking = a.tracker.Observe(full, info)
	}
	return nil
}

// checkpointResults records the results in one Job checkpoint, and completes a Job that has no other item
// left.
func (a *jobRestoreRunner) checkpointResults(ctx context.Context, outputs []*finishedOutput) error {
	if len(outputs) == 0 {
		return nil
	}
	var summary restoreSummary
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		summary = restoreSummary{}
		for _, output := range outputs {
			if err := checkpointResult(tx, &summary, output.copy, output.result); err != nil {
				return err
			}
		}
		return completeWhenSettled(tx)
	}); err != nil {
		return err
	}
	a.advanceSummary(summary)
	return nil
}

// checkpointResult records one output's facts and settles all equivalent Media candidates of its item.
func checkpointResult(tx *gorm.DB, summary *restoreSummary, copy *copyCandidate, result *library.RestoreResult) error {
	// Every candidate of an item shares its state, so completing its pending candidates also
	// tells the summary what the item reported before this checkpoint.
	updated := tx.Model(&Copy{}).Where("item_id = ? AND status = ?", copy.ItemID, entity.CopyStatus_COPY_STATUS_PENDING).
		Update("status", entity.CopyStatus_COPY_STATUS_COMPLETED)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 0 {
		summary.add(true, nil, -1)
	} else {
		// A repeated checkpoint replaces the earlier outcome of an already completed item.
		var completed []int64
		if err := tx.Model(&Copy{}).Where("item_id = ?", copy.ItemID).Limit(1).Pluck("id", &completed).Error; err != nil {
			return err
		}
		if len(completed) == 0 {
			return fmt.Errorf("Restore item is missing, item_id=%d", copy.ItemID)
		}
		var previous []File
		if err := tx.Where("item_id = ?", copy.ItemID).Limit(1).Find(&previous).Error; err != nil {
			return err
		}
		var old *File
		if len(previous) != 0 {
			old = &previous[0]
		}
		summary.add(false, old, -1)
	}

	message := "Restored"
	switch result.Outcome {
	case library.RestoreReconnected:
		message = "Original reconnected"
	case library.RestoreNewFile:
		message = "Restored as a new File"
	case library.RestoreIgnored:
		message = "Restored without linking: ignored path"
	case library.RestoreDamaged:
		message = "Damaged output retained; not linked"
	}
	output := &File{ItemID: copy.ItemID, Path: copy.TargetPath, ResultCompleted: true, ResultLinked: result.ResultFileID != 0,
		ResultDamaged: result.Outcome == library.RestoreDamaged,
		ResultDetail: &entity.RestoreResultDetail{ActualSignature: result.ActualSignature, ActualSize: result.ActualSize,
			Message: message, ResultFileId: result.ResultFileID}}
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "item_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"result_completed", "result_linked", "result_damaged", "result_detail"}),
	}).Create(output).Error; err != nil {
		return err
	}
	summary.add(false, output, 1)
	return nil
}

// completeWhenSettled completes a READY Job whose items are all settled. Indexing owns its final
// checkpoint, so a Job still being prepared stays as it is.
func completeWhenSettled(tx *gorm.DB) error {
	// Only the existence of an unsatisfied item matters.
	var pending []int64
	if err := tx.Model(&Copy{}).Where("status = ?", entity.CopyStatus_COPY_STATUS_PENDING).
		Limit(1).Pluck("id", &pending).Error; err != nil {
		return err
	}
	if len(pending) != 0 {
		return nil
	}

	// Completion moves the manifest position with the state: both describe the same Job.
	return executor.UpdateJobStatus(tx, entity.JobStatus_JOB_STATUS_READY, entity.JobStatus_JOB_STATUS_COMPLETED)
}
