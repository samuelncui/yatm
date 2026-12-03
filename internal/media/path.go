package media

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
)

// canonicalDirectory resolves the root of a Media's files, an LTFS or Disc mount, a Volume root or a
// staging directory, to its actual directory.
func canonicalDirectory(value string) (string, error) {
	// Reject unrepresentable input before native resolution can discard any component.
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("Media root must be UTF-8 text without NUL, root=%q", value)
	}
	cleaned := filepath.Clean(value)
	if cleaned == "." || !filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("Media root must be absolute, root=%q", value)
	}

	// Resolve the actual directory while preserving whitespace and literal backslashes.
	canonical, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", fmt.Errorf("resolve Media root failed, root=%q, %w", cleaned, err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("stat Media root failed, root=%q, %w", canonical, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("Media root is not a directory, root=%q", canonical)
	}
	return canonical, nil
}

// ResolveSourcePath resolves one existing regular Media file without following symlinks.
func ResolveSourcePath(root, relative string) (string, error) {
	resolved, exists, err := resolvePath(root, relative)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("inspect Media path failed, path=%q, %w", relative, fs.ErrNotExist)
	}
	return resolved, nil
}

// resolveTargetPath resolves one Media target, which may not exist yet, while rejecting existing symlink
// components.
func resolveTargetPath(root, relative string) (string, error) {
	resolved, _, err := resolvePath(root, relative)
	return resolved, err
}

// resolvePath resolves relative below root without following symlinks, and reports whether every
// component exists. A component that is missing ends the walk, as nothing below it can exist.
func resolvePath(root, relative string) (string, bool, error) {
	// Resolve the trusted root and reject a lexical escape before inspecting components.
	if err := entity.ValidateRelativePath(relative); err != nil {
		return "", false, err
	}
	canonical, err := canonicalDirectory(root)
	if err != nil {
		return "", false, err
	}
	result := filepath.Join(canonical, filepath.FromSlash(relative))

	// Walk every existing component so a symlink cannot redirect Media I/O outside the root.
	current := canonical
	parts := strings.Split(filepath.FromSlash(relative), string(filepath.Separator))
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			return result, false, nil
		}
		if statErr != nil {
			return "", false, fmt.Errorf("inspect Media path failed, path=%q, %w", relative, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("Media path contains a symlink, path=%q", relative)
		}
		last := index == len(parts)-1
		if !last && !info.IsDir() {
			return "", false, fmt.Errorf("Media path parent is not a directory, path=%q", relative)
		}
		if last && !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("Media path is not a regular file, path=%q", relative)
		}
	}
	return result, true, nil
}
