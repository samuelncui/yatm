package media

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/samuelncui/yatm/entity"
)

// PathEntry describes what already holds a path on Media.
type PathEntry struct {
	Exists, Directory bool
}

// PathNamer chooses the Media path of each file a write session accepts. A taken name takes the
// next number from the one naming function; a directory that already exists is reused. Existing
// holds the entries the Media had before the write. Planned reports whether a file of the write
// ahead of relative is itself named path, which neither Existing nor the namer holds, because the
// namer remembers only the paths
// it chose that differ from the requested one (numbered or suffixed names) and every directory.
type PathNamer struct {
	Existing func(path string) (PathEntry, error)
	Planned  func(path, relative string) (bool, error)
	// Reserved is a name at the root of the Media that no copy takes, as if a file held it.
	Reserved string

	mu     sync.Mutex
	chosen map[string]bool
}

// Resolve returns the Media path for relative, with suffix appended to its last name.
func (n *PathNamer) Resolve(relative, suffix string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.chosen == nil {
		n.chosen = make(map[string]bool)
	}
	parts := strings.Split(relative, "/")
	resolved := make([]string, 0, len(parts))
	claims := make([]string, 0, len(parts))
	directory := ""
	for index, part := range parts {
		leaf := index == len(parts)-1
		if leaf {
			part += suffix
		}
		name, err := entity.ResolveName(part, func(candidate string) (bool, error) {
			entry, err := n.lookup(directory+candidate, relative)
			if leaf {
				return entry.Exists, err
			}
			return entry.Exists && !entry.Directory, err
		})
		if err != nil {
			return "", err
		}
		directory += name
		resolved = append(resolved, name)
		claims = append(claims, directory)
		directory += "/"
	}
	chosen := strings.Join(resolved, "/")
	for index, claim := range claims {
		if directory := index < len(claims)-1; directory || chosen != relative {
			n.chosen[claim] = directory
		}
	}
	return chosen, nil
}

// Release gives up the name Resolve chose for a file the write then refused, so the file offered
// again is named as if it had not been offered. A name equal to the requested one holds no claim.
func (n *PathNamer) Release(path string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if directory, found := n.chosen[path]; found && !directory {
		delete(n.chosen, path)
	}
}

// lookup finds what holds path before the write of relative: the reserved name, a path this write chose,
// another file of the write named path, or an entry the Media already had.
func (n *PathNamer) lookup(path, relative string) (PathEntry, error) {
	if path == n.Reserved {
		return PathEntry{Exists: true}, nil
	}
	if directory, found := n.chosen[path]; found {
		return PathEntry{Exists: true, Directory: directory}, nil
	}
	if n.Planned != nil && path != relative {
		planned, err := n.Planned(path, relative)
		if err != nil || planned {
			return PathEntry{Exists: planned}, err
		}
	}
	if n.Existing == nil {
		return PathEntry{}, nil
	}
	return n.Existing(path)
}

// ExistingPath reports what already holds a path under a mounted Media root or in the Library's
// record of the Media. A recorded copy whose file is gone still holds its path, so the new Position
// cannot collide with it; recorded is nil for a Media without a record.
func ExistingPath(root string, recorded func(string) (PathEntry, error)) func(string) (PathEntry, error) {
	return func(relative string) (PathEntry, error) {
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(relative)))
		if err == nil {
			return PathEntry{Exists: true, Directory: info.IsDir()}, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return PathEntry{}, fmt.Errorf("inspect Media path failed, path=%q, %w", relative, err)
		}
		if recorded == nil {
			return PathEntry{}, nil
		}
		return recorded(relative)
	}
}
