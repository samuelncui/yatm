package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/ignore"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

// ErrAccessExcluded identifies intentional boundary and resource exclusions, not inspection failures.
var ErrAccessExcluded = usertext.With(errors.New("path is excluded from permitted access"), "YATM does not have access to this path. Use a path that paths.access in config.yaml allows and that contains no symbolic link.")

// AccessRanges returns configured administrator boundaries.
func (e *Executor) AccessRanges() []AccessRange {
	return append([]AccessRange{}, e.paths.Access...)
}

// LocationRoot validates a directory against administrator boundaries without following user symlinks.
func (e *Executor) LocationRoot(value string) (string, error) {
	// A relative input is only unambiguous when a single administrator boundary exists.
	ranges := e.access
	if !filepath.IsAbs(value) {
		if len(ranges) != 1 {
			return "", usertext.With(fmt.Errorf("an absolute directory path is required"), "Type the full path of the directory. The path must start with \"/\".")
		}
		value = filepath.Join(ranges[0].root, value)
	}
	value, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	var failures, exclusions []error
	for _, access := range ranges {
		root, err := authorizedDirectory(access.root, access.matcher, value)
		if err != nil {
			if errors.Is(err, ErrAccessExcluded) {
				exclusions = append(exclusions, err)
			} else {
				failures = append(failures, err)
			}
			continue
		}
		return root, nil
	}
	if len(failures) > 0 {
		return "", fmt.Errorf("inspect permitted directory %q failed: %w", value, errors.Join(failures...))
	}
	if len(exclusions) > 0 {
		return "", fmt.Errorf("directory %q is not permitted: %w", value, errors.Join(exclusions...))
	}
	return "", fmt.Errorf("directory %q is outside permitted access: %w", value, ErrAccessExcluded)
}

func authorizedDirectory(root string, matcher *ignore.Matcher, value string) (string, error) {
	// Canonicalize only the administrator-owned root; descendants may not traverse symlinks.
	base, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", usertext.With(fmt.Errorf("resolve source access boundary failed, %w", err), "YATM cannot read %q, a directory of paths.access in config.yaml. Make sure that its disk is mounted.", root)
	}
	relative, err := filepath.Rel(base, filepath.Clean(value))
	if err != nil {
		return "", err
	}
	if !filepath.IsLocal(relative) {
		relative, err = filepath.Rel(canonical, filepath.Clean(value))
		if err != nil || !filepath.IsLocal(relative) {
			return "", fmt.Errorf("online root escapes source boundary %q: %w", value, ErrAccessExcluded)
		}
	}

	// Each discovered descendant must be a real directory; an inaccessible root is not empty.
	resolved := canonical
	if relative != "." {
		if matcher.Match(filepath.ToSlash(relative), true) {
			return "", fmt.Errorf("directory is excluded by administrator rules: %w", ErrAccessExcluded)
		}
		parts := strings.Split(relative, string(filepath.Separator))
		for _, part := range parts {
			resolved = filepath.Join(resolved, part)
			info, err := os.Lstat(resolved)
			if err != nil {
				return "", usertext.With(fmt.Errorf("inspect online root failed, %w", err), "YATM cannot read the directory %q. Make sure that it exists and that its disk is mounted.", resolved)
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return "", usertext.With(fmt.Errorf("online root is not a real directory %q: %w", resolved, ErrAccessExcluded), "%q is a file or a symbolic link. Select a real directory.", resolved)
			}
		}
	}
	directory, err := os.Open(resolved)
	if err != nil {
		return "", usertext.With(fmt.Errorf("open online root failed, %w", err), "YATM cannot read the directory %q. Make sure that the service has permission to read it.", resolved)
	}
	defer directory.Close()
	info, err := directory.Stat()
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", usertext.With(fmt.Errorf("online root is not a directory %q: %w", resolved, ErrAccessExcluded), "%q is a file or a symbolic link. Select a real directory.", resolved)
	}
	return resolved, nil
}

// CanonicalConfiguredPath freezes a trusted configuration path, including nonexistent descendants.
// A dangling symlink is followed, so the result names where a write through the path would land.
func CanonicalConfiguredPath(value string) (string, error) {
	// Resolve existing administrator-owned ancestors even before a Job/SQLite sidecar is created.
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	ancestor, suffix := absolute, ""
	for {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			return filepath.Join(resolved, suffix), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}

		// The deepest existing component can only be a dangling link; continue from its target.
		if info, lstatErr := os.Lstat(ancestor); lstatErr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(ancestor)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				directory, err := filepath.EvalSymlinks(filepath.Dir(ancestor))
				if err != nil {
					return "", err
				}
				target = filepath.Join(directory, target)
			}
			ancestor = filepath.Clean(target)
			continue
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(ancestor), suffix)
		ancestor = parent
	}
}

// CheckLocation applies the current installation access boundary at use time.
func (e *Executor) CheckLocation(source *library.Location) (string, error) {
	// A Location registered for another Executor cannot be read through this installation.
	if source.ExecutorID != localExecutorID {
		return "", library.ErrLocationUnverified
	}
	root, err := e.LocationRoot(source.RootPath)
	if err != nil {
		return "", err
	}
	if root != source.RootPath {
		return "", usertext.With(fmt.Errorf("online root is not the canonical path; update the Location"), "The path of this Location contains a symbolic link. Change the path to %q.", root)
	}

	return root, nil
}

type locationAccessRange struct {
	prefix  string
	matcher *ignore.Matcher
}

func (e *Executor) locationAccessRanges(root string) []locationAccessRange {
	// Bind only ranges containing the registered root, preserving explicit-path authorization.
	ranges := make([]locationAccessRange, 0, len(e.access))
	for _, access := range e.access {
		base, err := CanonicalConfiguredPath(access.root)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(base, root)
		if err != nil || !filepath.IsLocal(relative) {
			continue
		}
		if relative == "." {
			relative = ""
		}
		ranges = append(ranges, locationAccessRange{filepath.ToSlash(relative), access.matcher})
	}
	return ranges
}

// LocationExcluded applies the administrator boundary of the Location's root and its user Ignore
// rules to one relative path, as browsing and collection do.
func (e *Executor) LocationExcluded(location *library.Location, relative string, directory bool) bool {
	return !e.originalAccess(location.RootPath)(relative, directory) || location.Ignored(relative, directory)
}

func (e *Executor) originalAccess(root string) func(string, bool) bool {
	// Explicit reads and directory scopes share the registered-root range binding.
	ranges := e.locationAccessRanges(root)

	// Excluded ancestors cannot be implicitly reopened by an exception for a child.
	return func(relative string, directory bool) bool {
		for _, access := range ranges {
			joined := filepath.ToSlash(filepath.Join(access.prefix, relative))
			if !access.matcher.Match(joined, directory) {
				return true
			}
		}
		return false
	}
}

// OriginalResolver resolves selected Files' current originals for one bounded page. The page
// shares one catalog read, one admission per Location and one ancestor check per parent directory.
type OriginalResolver struct {
	exe       *Executor
	originals map[int64]*library.FileLocation
	locations map[int64]*library.Location
	roots     map[int64]string
	parents   map[string]error
}

// NewOriginalResolver reads the recorded originals of the given Files once.
func (e *Executor) NewOriginalResolver(ctx context.Context, ids []int64) (*OriginalResolver, error) {
	facts, err := e.lib.ReadFileFacts(ctx, ids, false, false)
	if err != nil {
		return nil, err
	}
	originals := make(map[int64]*library.FileLocation, len(facts))
	for id, row := range facts {
		if row.Original != nil {
			originals[id] = row.Original
		}
	}
	return &OriginalResolver{exe: e, originals: originals, locations: make(map[int64]*library.Location),
		roots: make(map[int64]string), parents: make(map[string]error)}, nil
}

// OriginalError is the failure of one original, which says nothing about any other: it is missing, cannot be
// inspected, or is not an ordinary file that may be read.
type OriginalError struct{ Err error }

func (e *OriginalError) Error() string { return e.Err.Error() }

func (e *OriginalError) Unwrap() error { return e.Err }

// Resolve returns the current validated path for one selected File's original. An OriginalError is that
// File's own; any other error also concerns the other originals, such as an unavailable Location.
func (r *OriginalResolver) Resolve(ctx context.Context, expected *entity.ExpectedFile) (string, int64, error) {
	if expected == nil || expected.FileId <= 0 {
		return "", 0, fmt.Errorf("selected File identity is missing")
	}

	// The one-to-one recorded original is authoritative; another File's equal content is not a fallback.
	original := r.originals[expected.FileId]
	if original == nil {
		return "", 0, &OriginalError{fmt.Errorf("File %d has no original; automatic Restore is not supported", expected.FileId)}
	}
	filename, info, err := r.check(ctx, original)
	if err != nil {
		return "", 0, fmt.Errorf("File %d original is unavailable: %w", expected.FileId, err)
	}
	if !info.Mode().IsRegular() {
		return "", 0, &OriginalError{fmt.Errorf("File %d original is not an ordinary file", expected.FileId)}
	}
	return filename, original.LocationID, nil
}

func (r *OriginalResolver) check(ctx context.Context, original *library.FileLocation) (string, os.FileInfo, error) {
	// Admit each Location once per page.
	location, root := r.locations[original.LocationID], r.roots[original.LocationID]
	if location == nil {
		var err error
		if location, err = r.exe.lib.GetLocation(ctx, original.LocationID); err != nil {
			return "", nil, err
		}
		if root, err = r.exe.CheckLocation(location); err != nil {
			return "", nil, err
		}
		r.locations[location.ID], r.roots[location.ID] = location, root
	}

	// Validate physical ancestors once per parent directory, then the leaf itself.
	if err := entity.ValidateRelativePath(original.Path); err != nil {
		return "", nil, &OriginalError{err}
	}
	full := filepath.Join(root, filepath.FromSlash(original.Path))
	parent := filepath.Dir(full)
	err, checked := r.parents[parent]
	if !checked {
		_, err = r.exe.LocationRoot(parent)
		r.parents[parent] = err
	}
	if err != nil {
		return "", nil, &OriginalError{err}
	}
	info, err := os.Lstat(full)
	if err != nil {
		return "", nil, &OriginalError{err}
	}
	if !r.exe.originalAccess(root)(original.Path, info.IsDir()) {
		return "", nil, &OriginalError{ErrAccessExcluded}
	}
	return full, info, nil
}
