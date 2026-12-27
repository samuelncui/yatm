package restore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/usertext"
)

// outputNames is what choosing outputs for many items learns, so that it does not ask again for each of them.
type outputNames struct {
	// numbers is where the numbering of each desired path reached, so that items sharing a path do not probe
	// the names already given out; an unnumbered path has no entry.
	numbers map[string]int
	// original tells of the desired paths of one page of items whether a Library original owns them.
	original map[string]bool
}

// readOriginals tells of each output path of a page of items whether a Library original owns it.
func (a *jobRestoreRunner) readOriginals(ctx context.Context, outputs []string) (map[string]bool, error) {
	owned := make(map[string]bool, len(outputs))
	if a.destination.GetLocationId() == 0 {
		return owned, nil
	}
	paths := make([]string, 0, len(outputs))
	for _, output := range outputs {
		paths = append(paths, path.Join(a.destination.Path, output))
	}
	originals, err := a.exe.Lib().ReadFileOriginalsAt(ctx, a.destination.LocationId, paths)
	if err != nil {
		return nil, err
	}
	for index, output := range outputs {
		owned[output] = originals[paths[index]] != nil
	}
	return owned, nil
}

// outputTaken reports whether another selected version or a Library original owns the output path.
func (a *jobRestoreRunner) outputTaken(ctx context.Context, itemID int64, candidate string, names *outputNames) (bool, error) {
	// Only nonempty paths reserve outputs; pending empty rows must not enter this lookup.
	// Match the existing partial index predicate so each candidate avoids a manifest-wide scan.
	var count int64
	if err := a.db.WithContext(ctx).Model(&File{}).
		Where("path = ? AND path <> '' AND item_id <> ?", candidate, itemID).Count(&count).Error; err != nil {
		return false, err
	}
	if count > 0 {
		return true, nil
	}

	// Never choose an output already associated with a Library original.
	if a.destination.GetLocationId() == 0 {
		return false, nil
	}
	if names != nil {
		if owned, known := names.original[candidate]; known {
			return owned, nil
		}
	}
	owner, err := a.exe.Lib().GetFileLocationAtPath(
		ctx, a.destination.LocationId, path.Join(a.destination.Path, candidate),
	)
	return owner != nil, err
}

// chooseOutput returns the first numbered name of desired that no other selected version or Library
// original owns and that accept admits; a nil accept admits the first such name. A caller that
// chooses for many items passes names.
func (a *jobRestoreRunner) chooseOutput(
	ctx context.Context, itemID int64, desired string, names *outputNames, accept func(string) (bool, error),
) (string, error) {
	directory, first := path.Dir(desired), 0
	if names != nil {
		first = names.numbers[desired]
	}
	name, number, err := entity.ResolveNameFrom(path.Base(desired), first, func(name string) (bool, error) {
		// Choose the next deterministic candidate without continuing a canceled operation.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		candidate := path.Join(directory, name)
		if taken, err := a.outputTaken(ctx, itemID, candidate, names); taken || err != nil {
			return taken, err
		}
		if accept == nil {
			return false, nil
		}
		accepted, err := accept(candidate)
		return !accepted, err
	})
	if err != nil {
		return "", err
	}
	if names != nil && number > 0 {
		names.numbers[desired] = number
	}
	return path.Join(directory, name), nil
}

// claimOutput creates the item's output exclusively before the engine replaces it with transferred bytes.
// The filesystem reports any existing entry, including a case- or normalization-equivalent name,
// as EEXIST; the next conflict name is then tried. A path this Job already claimed is kept.
func (a *jobRestoreRunner) claimOutput(ctx context.Context, outputs *executor.RestoreOutputs, copy *copyCandidate) error {
	output := copy.file
	if output.OutputReadMediaID != 0 {
		created, err := createOutput(outputs, copy.TargetPath)
		if err != nil || created {
			return err
		}
		if !a.emptyOutput(copy.TargetPath) {
			return &restoreItemError{usertext.With(fmt.Errorf("reserved Restore output changed: %q", copy.TargetPath), "A different file is at the output path %q. Move that file. Then load the same Media again.", copy.TargetPath)}
		}
		return nil
	}

	// The path assigned at preparation, which no other item has, stays the item's output while it is still free.
	if output.Path != "" && !copy.originalAtTarget {
		created, err := createOutput(outputs, output.Path)
		if err != nil {
			return err
		}
		if created {
			copy.TargetPath = output.Path
			return nil
		}
	}
	target, err := a.chooseOutput(ctx, copy.ItemID, output.Selected.GetDesiredPath(), nil, func(candidate string) (bool, error) {
		return createOutput(outputs, candidate)
	})
	if err != nil {
		return err
	}
	copy.TargetPath = target
	return nil
}

// outputPath returns the path of an output. A path error, such as a file where one of its directories
// belongs, is the item's own failure; a denied or unsafe path stops the attempt.
func outputPath(outputs *executor.RestoreOutputs, relative string) (string, error) {
	filename, err := outputs.Path(relative)
	var own *fs.PathError
	if errors.As(err, &own) {
		return "", &restoreItemError{fmt.Errorf("reach Restore output failed, path=%q, %w", relative, err)}
	}
	return filename, err
}

// createOutput reuses existing directories and creates an empty output only when its name is free.
func createOutput(outputs *executor.RestoreOutputs, relative string) (bool, error) {
	filename, err := outputPath(outputs, relative)
	if err != nil {
		return false, err
	}
	parent := filepath.Dir(filename)
	if err := os.MkdirAll(parent, os.ModePerm); err != nil {
		return false, &restoreItemError{usertext.With(fmt.Errorf("create Restore output directory failed, path=%q, %w", relative, err), "YATM cannot create %q at the destination. Check the permissions and free space. Then try again.", relative)}
	}
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, &restoreItemError{usertext.With(fmt.Errorf("create Restore output failed, path=%q, %w", relative, err), "YATM cannot create %q at the destination. Check the permissions and free space. Then try again.", relative)}
	}
	return true, file.Close()
}

// emptyOutput reports whether relative still holds only the empty output that claimOutput creates.
func (a *jobRestoreRunner) emptyOutput(relative string) bool {
	info, err := os.Lstat(a.restoreTarget(relative))
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

// releaseOutput removes a still-empty claim after a failed transfer; a retry creates it again.
func (a *jobRestoreRunner) releaseOutput(ctx context.Context, copy *copyCandidate) {
	if copy.Size == 0 || !a.emptyOutput(copy.TargetPath) {
		return
	}
	if err := os.Remove(a.restoreTarget(copy.TargetPath)); err != nil && !os.IsNotExist(err) {
		a.logger.WithContext(ctx).WithError(err).Warnf("remove empty Restore output failed, path=%q", copy.TargetPath)
	}
}

func (a *jobRestoreRunner) outputMatches(
	ctx context.Context, outputs *executor.RestoreOutputs, relative string, signature []byte, size int64,
) (matched, exists bool, err error) {
	// Cancellation and an unsafe path stop the attempt before any file-local work.
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	filename, err := outputPath(outputs, relative)
	if err != nil {
		return false, false, err
	}

	// A failure inspecting this admitted output must not discard independent candidates.
	info, err := os.Lstat(filename)
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, &restoreItemError{usertext.With(fmt.Errorf("inspect existing Restore output failed, path=%q, %w", relative, err), "YATM cannot read the existing file %q at the destination. Check the file and its disk.", relative)}
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return false, true, nil
	}

	// Actual-byte verification can fail per file; cancellation still stops the whole attempt.
	facts, err := a.exe.VerifyObservedContent(ctx, filename)
	if err != nil {
		if stopped := ctx.Err(); stopped != nil {
			return false, true, stopped
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, true, err
		}
		return false, true, &restoreItemError{usertext.With(fmt.Errorf("verify existing Restore output failed, path=%q, %w", relative, err), "YATM cannot read the existing file %q at the destination. Check the file and its disk.", relative)}
	}
	return len(signature) > 0 && bytes.Equal(facts.Signature, signature), true, nil
}

// checkStaged looks again at the outputs that earlier attempts staged and that have no result yet, before
// this one reads: those of the loaded Media, those of its pending files and those that needed no Media. The
// Job was idle meanwhile, so only an output that still holds its verified bytes stays staged and can be
// published. Any other is pending again: a missing or empty one is written and read again, and other
// content fails its file when the read comes to it.
func (a *jobRestoreRunner) checkStaged(ctx context.Context, mediaID int64) error {
	due := a.db.Model(&Copy{}).Select("1").Where("copies.item_id = files.item_id AND copies.status = ? AND copies.media_id = ?",
		entity.CopyStatus_COPY_STATUS_PENDING, mediaID)
	for after, more := int64(0), true; more; {
		var files []File
		if err := a.db.WithContext(ctx).Where("item_id > ? AND output_stage >= ? AND result_completed = ? AND (output_read_media_id IN ? OR EXISTS (?))",
			after, entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_READY, false, []int64{mediaID, scratchMediaID}, due).
			Order("item_id").Limit(batchSize).Find(&files).Error; err != nil {
			return fmt.Errorf("query staged Restore outputs failed, %w", err)
		}
		if len(files) == 0 {
			return nil
		}
		more = len(files) == batchSize
		outputs, err := a.exe.OpenRestoreOutputs(ctx, a.destination)
		if err != nil {
			return err
		}

		// Only unsafe paths and cancellation stop the check; an output that cannot be read is not verified.
		var changed []int64
		for i := range files {
			after = files[i].ItemID
			held, err := a.holdsStaged(ctx, outputs, &files[i])
			var local *restoreItemError
			if err != nil && !errors.As(err, &local) {
				return err
			}
			if !held {
				a.logger.WithContext(ctx).WithError(err).Warnf("Restore output changed since it was verified, path=%q", files[i].Path)
				changed = append(changed, files[i].ItemID)
			}
		}
		if len(changed) == 0 {
			continue
		}
		if err := a.db.WithContext(ctx).Model(&File{}).Where("item_id IN ?", changed).Updates(map[string]any{
			"output_stage": entity.RestoreOutputStage_RESTORE_OUTPUT_STAGE_PENDING, "result_damaged": false, "result_detail": nil,
		}).Error; err != nil {
			return fmt.Errorf("record changed Restore outputs failed, %w", err)
		}
	}
	return nil
}

// holdsStaged reports whether an output still holds the bytes this Job verified before it staged them.
// Verified bytes received the selected version's mode/mtime before staging, so an unchanged size, mode and
// mtime suffice. Damaged bytes and those of a migrated Job keep no version metadata and are always verified
// by content.
func (a *jobRestoreRunner) holdsStaged(ctx context.Context, outputs *executor.RestoreOutputs, file *File) (bool, error) {
	filename, err := outputPath(outputs, file.Path)
	if err != nil {
		return false, err
	}
	signature, size := file.ResultDetail.GetActualSignature(), file.ResultDetail.GetActualSize()
	// A Restore never adds setuid or setgid, so a verified output may lack those of its version.
	version := fs.FileMode(file.Selected.GetMode()) & restoredModeBits
	if !file.ResultDamaged && file.Selected.GetFileVersionId() != 0 {
		info, err := os.Lstat(filename)
		if err == nil && info.Mode().IsRegular() && info.Size() == size &&
			info.Mode()&restoredModeBits|version&ownerModeBits == version &&
			info.ModTime().UnixNano() == file.Selected.GetMtimeNs() {
			return true, nil
		}
	}

	// The content verification that follows a mismatch reports inspection failures.
	matched, _, err := a.outputMatches(ctx, outputs, file.Path, signature, size)
	return matched, err
}

// restoredModeBits are the mode bits a Restore applies from the selected version. Those of ownerModeBits let a
// program run as the file's owner or group, so a Restore only keeps them.
const (
	ownerModeBits    = fs.ModeSetuid | fs.ModeSetgid
	restoredModeBits = fs.ModePerm | ownerModeBits | fs.ModeSticky
)

// restoreMetadata applies the version's mode and mtime to an output. It never adds a bit of ownerModeBits: the
// transfer sets one only from a source that records the owner, so only an output that carries it keeps it.
// leftOut reports that the output lacks such a bit of its version.
func (a *jobRestoreRunner) restoreMetadata(relative string, mode uint32, mtime int64) (leftOut bool, err error) {
	// Metadata belongs to the selected version, independently of the shared archive copy.
	filename := a.restoreTarget(relative)
	info, err := os.Lstat(filename)
	if err != nil {
		return false, err
	}
	permissions := fs.FileMode(mode) & restoredModeBits
	missing := permissions & ownerModeBits &^ info.Mode()
	if err := os.Chmod(filename, permissions&^missing); err != nil {
		return false, err
	}

	// The timestamp comes last so the mode change cannot move it.
	modified := time.Unix(0, mtime)
	return missing != 0, os.Chtimes(filename, modified, modified)
}
