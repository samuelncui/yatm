package files

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

// validateTrash accepts the reserved Trash directory; a symlink or file of that name is not it.
func validateTrash(root string) error {
	info, err := os.Lstat(filepath.Join(root, library.LocationTrashDirectory))
	if err != nil {
		return fmt.Errorf("inspect Trash failed, %w", err)
	}
	if !info.IsDir() {
		return usertext.With(fmt.Errorf("Trash is not a directory"), "The name .trash in this Location is not a directory. Rename that item. Then delete again.")
	}
	return nil
}

func (s *locationTree) trashTarget(ctx context.Context, item *Item) (string, error) {
	// Operation and item identities reserve an exclusive, collision-free output container.
	container, err := s.trashContainer(ctx, uuid.NewSHA1(s.operationID, []byte(strconv.FormatInt(item.ID, 10))))
	if err != nil {
		return "", err
	}
	return path.Join(container, path.Base(item.SourcePath)), nil
}

// trashContainer reserves the new, empty Trash container named batch and returns its path.
func (s *locationTree) trashContainer(ctx context.Context, batch uuid.UUID) (string, error) {
	// Validate boundaries before creating any managed directories.
	if err := s.op.protectedRange(ctx, s.location, library.LocationTrashDirectory, true); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	directory := filepath.Join(s.location.RootPath, library.LocationTrashDirectory)
	if err := ensureTrash(s.location.RootPath); err != nil {
		return "", err
	}
	same, err := executor.SameMount(s.location.RootPath, directory)
	if err != nil {
		return "", fmt.Errorf("inspect Trash mount failed, %w", err)
	}
	if !same {
		return "", usertext.With(fmt.Errorf("Trash must be on the Location filesystem"), "The .trash directory is on another file system. YATM cannot move items there. Delete them on the disk by hand.")
	}

	container := path.Join(library.LocationTrashDirectory, batch.String())
	if err := os.Mkdir(filepath.Join(s.location.RootPath, filepath.FromSlash(container)), 0700); err != nil {
		return "", fmt.Errorf("reserve Trash container failed, %w", err)
	}
	return container, nil
}

// ensureTrash creates the Trash directory on first use. Mkdir is atomic, so concurrent first uses
// need no lock, and an existing directory is the Trash whatever it holds.
func ensureTrash(root string) error {
	if err := os.Mkdir(filepath.Join(root, library.LocationTrashDirectory), 0700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("create Trash failed, %w", err)
	}
	return validateTrash(root)
}
