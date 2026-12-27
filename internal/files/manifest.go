package files

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

const batchSize = 128

func within(value, root string) bool { return value == root || strings.HasPrefix(value, root+"/") }

func (r *operation) protected(ctx context.Context, location *library.Location, relative string, info os.FileInfo) error {
	// A physical directory operation must not cross mount or registered-root responsibilities.
	if relative == "" {
		return fmt.Errorf("Location root is protected")
	}
	filename := filepath.Join(location.RootPath, filepath.FromSlash(relative))
	if info.Mode()&os.ModeSymlink != 0 {
		filename = filepath.Dir(filename)
	}
	same, err := executor.SameMount(location.RootPath, filename)
	if err != nil {
		return fmt.Errorf("check operation mount boundary failed, %w", err)
	}
	if !same {
		return usertext.With(fmt.Errorf("operation cannot cross a filesystem boundary: %q", relative), "The item %q is on another file system. YATM cannot change it. Change it on the disk by hand.", relative)
	}
	return r.protectedRange(ctx, location, relative, info.IsDir())
}

func (r *operation) protectedRange(ctx context.Context, location *library.Location, relative string, directory bool) error {
	full := filepath.Join(location.RootPath, filepath.FromSlash(relative))
	locations, err := r.registeredLocations(ctx)
	if err != nil {
		return err
	}
	for _, other := range locations {
		if other.ID == location.ID || other.ExecutorID != location.ExecutorID {
			continue
		}
		if within(filepath.ToSlash(full), filepath.ToSlash(other.RootPath)) || directory && within(filepath.ToSlash(other.RootPath), filepath.ToSlash(full)) {
			return usertext.With(fmt.Errorf("operation overlaps registered Location %q", other.Name), "This operation affects the Location %q. Select items outside that Location.", other.Name)
		}
	}
	return nil
}
