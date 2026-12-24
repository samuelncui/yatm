package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sync"
)

// Group is a disk group: the paths whose I/O takes turns. It is one disk, the set of disks under a
// device-mapper or md device, or one mount point when no disk can be found.
type Group struct {
	// Key identifies the group; paths with equal keys share it.
	Key string
	// Description names the group and why it was formed, for the log.
	Description string
}

// Grouper maps paths to disk groups. It resolves each filesystem device once and caches its group.
type Grouper struct {
	// device returns the filesystem device of an existing path, the cache key.
	device func(path string) (uint64, error)
	// resolve finds the group of a device seen for the first time from one of its paths.
	resolve func(path string, dev uint64) (Group, error)

	mu     sync.Mutex
	groups map[uint64]Group
}

func newGrouper(device func(string) (uint64, error), resolve func(string, uint64) (Group, error)) *Grouper {
	return &Grouper{device: device, resolve: resolve, groups: make(map[uint64]Group)}
}

// Group returns the disk group of path. A path that does not exist yet, such as a file about to be
// written, takes the group of its nearest existing parent directory.
func (g *Grouper) Group(path string) (Group, error) {
	// Find the device of the path or of its nearest existing parent.
	path, err := filepath.Abs(path)
	if err != nil {
		return Group{}, fmt.Errorf("resolve %s failed, %w", path, err)
	}
	dev, err := g.device(path)
	for errors.Is(err, fs.ErrNotExist) && path != filepath.Dir(path) {
		path = filepath.Dir(path)
		dev, err = g.device(path)
	}
	if err != nil {
		return Group{}, fmt.Errorf("find the device of %s failed, %w", path, err)
	}

	// Reuse the group of a device seen before.
	g.mu.Lock()
	group, ok := g.groups[dev]
	g.mu.Unlock()
	if ok {
		return group, nil
	}

	// Resolve a new device; concurrent first lookups resolve it alike.
	group, err = g.resolve(path, dev)
	if err != nil {
		return Group{}, fmt.Errorf("find the disk group of %s failed, %w", path, err)
	}
	g.mu.Lock()
	g.groups[dev] = group
	g.mu.Unlock()
	return group, nil
}

// mountGroup is the group of one mount point, used when no disk can be found for its filesystem.
func mountGroup(point, fstype, source, reason string) Group {
	return Group{
		Key:         "mount:" + point,
		Description: fmt.Sprintf("mount point %s (%s from %s, %s; one group per mount point)", point, fstype, source, reason),
	}
}
