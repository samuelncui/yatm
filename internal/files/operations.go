package files

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
)

// LibraryOperations lists what one Library entry offers. Listings show exactly this list and
// admission accepts exactly this list, so the web interface never offers a refused operation.
// Inside Trash an entry can be moved out or, with the permanent option, deleted for good; Trash
// accepts no new entries and cannot itself be moved or removed. A File can be copied only when it
// has a saved version, which saved states.
func LibraryOperations(file *library.File, inTrash, saved bool) []entity.FileOperationKind {
	const (
		move    = entity.FileOperationKind_FILE_OPERATION_KIND_MOVE
		cp      = entity.FileOperationKind_FILE_OPERATION_KIND_COPY
		mkdir   = entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR
		remove  = entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE
		scan    = entity.FileOperationKind_FILE_OPERATION_KIND_SCAN
		archive = entity.FileOperationKind_FILE_OPERATION_KIND_ARCHIVE
		update  = entity.FileOperationKind_FILE_OPERATION_KIND_UPDATE_METADATA
	)
	if file.ID == 0 {
		return []entity.FileOperationKind{mkdir, scan, archive}
	}
	if file.ID < 0 {
		return nil
	}
	if inTrash {
		return []entity.FileOperationKind{move, remove}
	}
	operations := []entity.FileOperationKind{move, remove, scan, archive, update}
	if file.Kind == entity.FileKind_FILE_KIND_DIRECTORY {
		return append(operations, mkdir, cp)
	}
	if saved {
		operations = append(operations, cp)
	}
	return operations
}

// LocationOperations lists what one live Location entry offers, under the same rule as
// LibraryOperations. Only a Trash payload entry can be moved out; the Location root, the
// Trash directory and batch containers offer nothing.
func LocationOperations(relative string, kind entity.EntryKind) []entity.FileOperationKind {
	if library.IsLocationTrashPath(relative) {
		if library.IsLocationTrashContent(relative) {
			return []entity.FileOperationKind{entity.FileOperationKind_FILE_OPERATION_KIND_MOVE}
		}
		return nil
	}
	var operations []entity.FileOperationKind
	if relative != "" {
		operations = append(operations, entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE)
	}
	if kind == entity.EntryKind_ENTRY_KIND_DIRECTORY {
		operations = append(operations, entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR)
	}
	if kind == entity.EntryKind_ENTRY_KIND_DIRECTORY || kind == entity.EntryKind_ENTRY_KIND_FILE {
		operations = append(operations, entity.FileOperationKind_FILE_OPERATION_KIND_SCAN, entity.FileOperationKind_FILE_OPERATION_KIND_ARCHIVE, entity.FileOperationKind_FILE_OPERATION_KIND_ADMIT)
	}
	if kind == entity.EntryKind_ENTRY_KIND_FILE {
		operations = append(operations, entity.FileOperationKind_FILE_OPERATION_KIND_UPDATE_METADATA)
	}
	return operations
}

// LocationEntryKind classifies a live entry by its mode.
func LocationEntryKind(mode os.FileMode) entity.EntryKind {
	switch {
	case mode.IsDir():
		return entity.EntryKind_ENTRY_KIND_DIRECTORY
	case mode.IsRegular():
		return entity.EntryKind_ENTRY_KIND_FILE
	case mode&os.ModeSymlink != 0:
		return entity.EntryKind_ENTRY_KIND_LINK
	default:
		return entity.EntryKind_ENTRY_KIND_OTHER
	}
}

// admitLibrary applies the operations a Library entry offers to every source and the destination
// of a request. An entry that does not exist is left to the planner, which reports it.
func (s *service) admitLibrary(ctx context.Context, spec *entity.FileOperationSpec) error {
	var ids []int64
	for _, source := range spec.Sources {
		ids = append(ids, source.GetFileId())
	}
	if spec.Destination != nil {
		ids = append(ids, spec.Destination.GetFileId())
	}
	lib := s.exe.Lib()
	rows, err := lib.ReadFileRows(ctx, ids)
	if err != nil {
		return err
	}
	selected := make([]*library.File, 0, len(rows))
	for _, file := range rows {
		selected = append(selected, file)
	}
	_, trashed, err := lib.ReadFilePlaces(ctx, selected)
	if err != nil {
		return err
	}
	saved, err := lib.ReadSavedFiles(ctx, ids)
	if err != nil {
		return err
	}
	offered := func(id int64) []entity.FileOperationKind {
		if id == library.Root.ID {
			return LibraryOperations(library.Root, false, false)
		}
		if file := rows[id]; file != nil {
			return LibraryOperations(file, trashed[id], saved[id])
		}
		return nil
	}

	if spec.Destination != nil {
		id := spec.Destination.GetFileId()
		if rows[id] != nil || id == library.Root.ID {
			if !slices.Contains(offered(id), entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR) {
				if id == library.TrashFileID || trashed[id] {
					return usertext.With(fmt.Errorf("Trash cannot be an operation destination"), "You cannot put items into the Trash this way. Select another destination.")
				}
				return usertext.With(fmt.Errorf("operation destination is not a directory"), "The destination is not a directory. Select a directory.")
			}
		}
	}
	// A selection holding a File without a saved version copies nothing; the first by name is stated.
	if spec.Kind == entity.FileOperationKind_FILE_OPERATION_KIND_COPY {
		var unsaved []string
		for _, source := range spec.Sources {
			id := source.GetFileId()
			if file := rows[id]; file != nil && file.Kind == entity.FileKind_FILE_KIND_REGULAR && !saved[id] && !trashed[id] {
				unsaved = append(unsaved, file.Name)
			}
		}
		if len(unsaved) != 0 {
			return usertext.With(fmt.Errorf("%w, name=%q", ErrNoSavedVersion, slices.Min(unsaved)), "The file %q has no saved version, so YATM cannot copy it. Archive it first.", slices.Min(unsaved))
		}
	}

	for _, source := range spec.Sources {
		id := source.GetFileId()
		if rows[id] == nil {
			continue
		}
		if id == library.TrashFileID {
			if spec.Kind == entity.FileOperationKind_FILE_OPERATION_KIND_COPY {
				return usertext.With(fmt.Errorf("Trash cannot be copied"), "You cannot copy the Trash. Select other items.")
			}
			return usertext.With(fmt.Errorf("Trash cannot be moved or removed"), "You cannot move or delete the Trash directory. Select items in it.")
		}
		if !slices.Contains(offered(id), spec.Kind) {
			return fmt.Errorf("operation is not available for this entry")
		}
		if spec.Kind != entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE {
			continue
		}
		inTrash := trashed[id]
		if inTrash && !s.permanent {
			return usertext.With(fmt.Errorf("deleting from Trash is permanent; use the permanent option to delete these entries"), "You can only delete items in the Trash permanently. Delete again with the permanent option.")
		}
		if !inTrash && s.permanent {
			return usertext.With(fmt.Errorf("the permanent option applies only to entries inside Trash"), "You can delete permanently only items in the Trash. Delete again without the permanent option.")
		}
	}
	return nil
}

// admitLocationSource applies the operations a live entry offers to one request source; the
// Location root is refused before this point.
func admitLocationSource(kind entity.FileOperationKind, relative string, info os.FileInfo) error {
	if !slices.Contains(LocationOperations(relative, LocationEntryKind(info.Mode())), kind) {
		return usertext.With(fmt.Errorf("Trash entries can only be moved out; delete them on disk by hand"), "You can only move items out of this Trash. Delete them on the disk by hand.")
	}
	return nil
}

// admitLocationDestination applies the operations a live directory offers to a destination.
func admitLocationDestination(relative string, info os.FileInfo) error {
	if !info.IsDir() {
		return usertext.With(fmt.Errorf("operation destination is not a directory"), "The destination is not a directory. Select a directory.")
	}
	if !slices.Contains(LocationOperations(relative, entity.EntryKind_ENTRY_KIND_DIRECTORY), entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR) {
		return usertext.With(fmt.Errorf("Trash cannot be an operation destination"), "You cannot put items into the Trash this way. Select another destination.")
	}
	return nil
}
