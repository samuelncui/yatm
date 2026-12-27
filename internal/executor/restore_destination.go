package executor

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/ignore"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

func (e *Executor) FreezeRestoreDestination(ctx context.Context, requested *entity.RestoreDestination) (*entity.RestoreDestination, error) {
	// Clients choose a registration and relative directory; they cannot provide the trusted root.
	if requested == nil || requested.LocationId <= 0 {
		return nil, fmt.Errorf("choose a Location")
	}
	location, err := e.lib.GetLocation(ctx, requested.LocationId)
	if err != nil {
		return nil, err
	}
	destination := &entity.RestoreDestination{LocationId: location.ID, RootPath: location.RootPath, ExecutorId: location.ExecutorID,
		Path: requested.Path}
	if _, err := e.RestoreOutputPath(ctx, destination, ""); err != nil {
		return nil, err
	}
	return destination, nil
}

// RestoreOutputPath checks a frozen destination and returns the path of one output below it.
func (e *Executor) RestoreOutputPath(ctx context.Context, destination *entity.RestoreDestination, relative string) (string, error) {
	outputs, err := e.OpenRestoreOutputs(ctx, destination)
	if err != nil {
		return "", err
	}
	return outputs.Path(relative)
}

// RestoreOutputs is a frozen destination whose Location, root and access rules were checked. A caller with
// many outputs opens it again for every page of them.
type RestoreOutputs struct {
	root   string // the Location's root
	path   string // the destination directory below root
	access []restoreAccess
}

// restoreAccess is one administrator range by its canonical root.
type restoreAccess struct {
	base    string
	matcher *ignore.Matcher
}

// OpenRestoreOutputs checks a frozen destination against the current registration and configuration.
func (e *Executor) OpenRestoreOutputs(ctx context.Context, destination *entity.RestoreDestination) (*RestoreOutputs, error) {
	// Configuration changes may invalidate a Job, but never redirect its output.
	if destination == nil {
		return nil, fmt.Errorf("Restore destination is missing")
	}
	// A migrated legacy manifest has an explicit frozen root but no registration identity.
	location := &library.Location{RootPath: destination.RootPath, ExecutorID: destination.ExecutorId, RestoreTarget: true}
	if destination.LocationId != 0 {
		var err error
		location, err = e.lib.GetLocation(ctx, destination.LocationId)
		if err != nil {
			return nil, err
		}
	}
	if location.RootPath == "" {
		return nil, fmt.Errorf("Restore output root is missing")
	}
	if location.RootPath != destination.RootPath || location.ExecutorID != destination.ExecutorId {
		return nil, library.ErrLocationConflict
	}
	root, err := e.restoreLocationRoot(location, destination.LocationId == 0)
	if err != nil {
		return nil, err
	}
	if destination.Path != "" {
		if err := entity.ValidateRelativePath(destination.Path); err != nil {
			return nil, err
		}
	}

	// Resolve the administrator ranges once for all outputs.
	outputs := &RestoreOutputs{root: root, path: destination.Path}
	for _, access := range e.access {
		if base, err := CanonicalConfiguredPath(access.root); err == nil {
			outputs.access = append(outputs.access, restoreAccess{base, access.matcher})
		}
	}
	return outputs, nil
}

// Path returns the path of one output, or of the destination directory for an empty relative path. It rejects
// symlinks, storage overlap and denied descendants. An fs.PathError concerns only the outputs below that path:
// a file is where their directory belongs, or it cannot be inspected.
func (o *RestoreOutputs) Path(relative string) (string, error) {
	if relative != "" {
		if err := entity.ValidateRelativePath(relative); err != nil {
			return "", err
		}
	}
	joined := filepath.Join(o.path, filepath.FromSlash(relative))
	if library.IsLocationTrashPath(filepath.ToSlash(joined)) {
		return "", usertext.With(fmt.Errorf("Restore output cannot be inside Trash"), "The Restore destination is in the Trash. Select another directory.")
	}
	full := filepath.Join(o.root, joined)
	allowed := false
	for _, access := range o.access {
		rel, err := filepath.Rel(access.base, full)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if !access.matcher.Match(filepath.ToSlash(rel), relative == "") {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("%w: Restore output is denied by administrator access rules", ErrAccessExcluded)
	}

	// Missing descendants may be created by the transfer, but existing components must be real paths.
	if joined == "." {
		return o.root, nil
	}
	parts := strings.Split(joined, string(filepath.Separator))
	current := o.root
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", usertext.With(fmt.Errorf("%w: Restore output traverses a symlink: %q", ErrAccessExcluded, current), "The Restore destination contains the symbolic link %q. Select another directory, or remove the link.", current)
		}
		if info.IsDir() {
			continue
		}
		if relative == "" {
			return "", usertext.With(fmt.Errorf("%w: Restore directory is not a directory: %q", ErrAccessExcluded, current), "The Restore destination %q is not a directory. Select a directory.", current)
		}
		if index < len(parts)-1 {
			return "", usertext.With(fmt.Errorf("a file is in the way of the output directory, %w", &fs.PathError{Op: "open", Path: current, Err: syscall.ENOTDIR}), "A file is in the place of a necessary directory. Move the file %q.", current)
		}
	}
	return full, nil
}

func (e *Executor) restoreLocationRoot(location *library.Location, legacy bool) (string, error) {
	if !legacy {
		return e.CheckLocation(location)
	}
	// Frozen legacy configuration may name a not-yet-created directory, never an untrusted raw request.
	root := location.RootPath
	if location.ExecutorID != localExecutorID || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return "", library.ErrLocationUnverified
	}
	if !e.originalAccess(root)("", true) {
		return "", usertext.With(fmt.Errorf("legacy Restore root is outside administrator access"), "YATM does not have access to the destination of this Restore. Add %q to paths.access in config.yaml.", root)
	}
	return root, nil
}
