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
)

// outputTaken reports whether another selected version or a Library original owns the output path.
func (a *jobRestoreRunner) outputTaken(ctx context.Context, itemID int64, candidate string) (bool, error) {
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
	owner, err := a.exe.Lib().GetFileLocationAtPath(
		ctx, a.destination.LocationId, path.Join(a.destination.Path, candidate),
	)
	return owner != nil, err
}

// chooseOutput returns the first numbered name of desired that no other selected version or Library
// original owns and that accept admits; a nil accept admits the first such name. A caller that
// chooses for many items at once passes numbers, which remembers where each desired path's numbering
// reached so that items sharing a path do not probe the names already given out; an unnumbered
// path has no entry.
func (a *jobRestoreRunner) chooseOutput(
	ctx context.Context, itemID int64, desired string, numbers map[string]int, accept func(string) (bool, error),
) (string, error) {
	directory := path.Dir(desired)
	name, number, err := entity.ResolveNameFrom(path.Base(desired), numbers[desired], func(name string) (bool, error) {
		// Choose the next deterministic candidate without continuing a canceled operation.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		candidate := path.Join(directory, name)
		if taken, err := a.outputTaken(ctx, itemID, candidate); taken || err != nil {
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
	if numbers != nil && number > 0 {
		numbers[desired] = number
	}
	return path.Join(directory, name), nil
}

// claimOutput creates the item's output exclusively before ACP replaces it with transferred bytes.
// The filesystem reports any existing entry, including a case- or normalization-equivalent name,
// as EEXIST; the next conflict name is then tried. A path this Job already claimed is kept.
func (a *jobRestoreRunner) claimOutput(ctx context.Context, copy *copyCandidate) error {
	var output File
	if err := a.db.WithContext(ctx).First(&output, "item_id = ?", copy.ItemID).Error; err != nil {
		return err
	}
	if output.OutputReadMediaID != 0 {
		created, err := a.createOutput(ctx, copy.TargetPath)
		if err != nil || created {
			return err
		}
		if !a.emptyOutput(copy.TargetPath) {
			return &restoreItemError{fmt.Errorf("reserved Restore output changed: %q", copy.TargetPath)}
		}
		return nil
	}

	// The path assigned at preparation stays the item's output while it is still free.
	if output.Path != "" {
		taken, err := a.outputTaken(ctx, copy.ItemID, output.Path)
		if err != nil {
			return err
		}
		if !taken {
			created, err := a.createOutput(ctx, output.Path)
			if err != nil {
				return err
			}
			if created {
				copy.TargetPath = output.Path
				return nil
			}
		}
	}
	target, err := a.chooseOutput(ctx, copy.ItemID, output.Selected.GetDesiredPath(), nil, func(candidate string) (bool, error) {
		return a.createOutput(ctx, candidate)
	})
	if err != nil {
		return err
	}
	copy.TargetPath = target
	return nil
}

// createOutput reuses existing directories and creates an empty output only when its name is free.
func (a *jobRestoreRunner) createOutput(ctx context.Context, relative string) (bool, error) {
	filename, err := a.exe.RestoreOutputPath(ctx, a.destination, relative)
	if err != nil {
		return false, err
	}
	parent := filepath.Dir(filename)
	if err := os.MkdirAll(parent, os.ModePerm); err != nil {
		return false, &restoreItemError{fmt.Errorf("create Restore output directory failed, path=%q, %w", relative, err)}
	}
	file, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, &restoreItemError{fmt.Errorf("create Restore output failed, path=%q, %w", relative, err)}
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

func (a *jobRestoreRunner) outputMatches(ctx context.Context, relative string, signature []byte, size int64) (matched, exists bool, err error) {
	// Invalid destination configuration or unsafe paths stop the attempt before any file-local work.
	filename, err := a.exe.RestoreOutputPath(ctx, a.destination, relative)
	if err != nil {
		return false, false, err
	}

	// A failure inspecting this admitted output must not discard independent candidates.
	info, err := os.Lstat(filename)
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, &restoreItemError{fmt.Errorf("inspect existing Restore output failed, path=%q, %w", relative, err)}
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return false, true, nil
	}

	// Actual-byte verification can fail per file; cancellation still stops the whole attempt.
	facts, err := executor.VerifyObservedContent(ctx, filename)
	if err != nil {
		if stopped := ctx.Err(); stopped != nil {
			return false, true, stopped
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, true, err
		}
		return false, true, &restoreItemError{fmt.Errorf("verify existing Restore output failed, path=%q, %w", relative, err)}
	}
	return len(signature) > 0 && bytes.Equal(facts.Signature, signature), true, nil
}

// outputUnchanged trusts an output staged by this Job without reading it: verified bytes received
// the selected version's mode/mtime before staging, so an unchanged size, mode and mtime suffice.
// Damaged bytes keep no version metadata and are always verified by content.
func (a *jobRestoreRunner) outputUnchanged(ctx context.Context, copy *copyCandidate, output *File) (bool, error) {
	if output.ResultDamaged || copy.FileVersionID == 0 {
		return false, nil
	}
	filename, err := a.exe.RestoreOutputPath(ctx, a.destination, output.Path)
	if err != nil {
		return false, err
	}
	// The content verification that follows a mismatch reports inspection failures.
	info, err := os.Lstat(filename)
	if err != nil {
		return false, nil
	}
	return info.Mode().IsRegular() && info.Size() == output.ResultDetail.GetActualSize() &&
		info.Mode()&restoredModeBits == fs.FileMode(copy.Mode)&restoredModeBits &&
		info.ModTime().UnixNano() == copy.MtimeNS, nil
}

// restoredModeBits are the mode bits a Restore applies from the selected version.
const restoredModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

func (a *jobRestoreRunner) restoreMetadata(relative string, mode uint32, mtime int64) error {
	// Metadata belongs to the selected version, independently of the shared archive copy.
	filename := a.restoreTarget(relative)
	permissions := fs.FileMode(mode) & restoredModeBits
	if err := os.Chmod(filename, permissions); err != nil {
		return err
	}
	modified := time.Unix(0, mtime)
	return os.Chtimes(filename, modified, modified)
}
