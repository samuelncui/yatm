package files

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/samuelncui/yatm/internal/usertext"
)

type locationTree struct {
	op          *operation
	location    *library.Location
	operationID uuid.UUID
}

func (s *locationTree) Stat(ctx context.Context, ref string) (treeops.Node, error) {
	// The reference is interpreted only within the already acquired Location boundary.
	if err := ctx.Err(); err != nil {
		return treeops.Node{}, err
	}
	relative := strings.TrimPrefix(ref, "path:")
	_, info, err := s.op.exe.CheckLocationPath(s.location, relative)
	if os.IsNotExist(err) {
		return treeops.Node{Ref: ref, Path: relative}, nil
	}
	if err != nil {
		return treeops.Node{}, err
	}
	if relative != "" {
		if err := s.op.protected(ctx, s.location, relative, info); err != nil {
			return treeops.Node{}, err
		}
	}
	return physicalNode(relative, info), nil
}

// excluded names the entry that the access rules keep an operation on its directory from reaching.
func excluded(relative string) error {
	return usertext.With(fmt.Errorf("%w, path=%q", executor.ErrAccessExcluded, relative), "The rules of paths.access in config.yaml exclude %q. Select items that do not contain it.", relative)
}

func physicalNode(relative string, info os.FileInfo) treeops.Node {
	parentPath := path.Dir(relative)
	if parentPath == "." {
		parentPath = ""
	}
	parent := "path:" + parentPath
	if relative == "" {
		parent = ""
	}
	size := int64(0)
	if info.Mode().IsRegular() {
		size = info.Size()
	}
	return treeops.Node{Ref: "path:" + relative, Parent: parent, Name: info.Name(), Path: relative,
		Directory: info.IsDir(), Exists: true, Size: size, Deletion: treeops.Recycle,
		Protected: library.IsLocationTrashPath(relative) && !library.IsLocationTrashContent(relative)}
}

func (s *locationTree) WalkChildren(ctx context.Context, parent treeops.Node, visit func(treeops.Node) error) error {
	// The shared reader owns bounded enumeration and metadata under the prepared parent.
	reader, err := s.op.exe.PrepareLocationDirectory(s.location, parent.Path)
	if err != nil {
		return err
	}

	// Physical traversal includes ignored children; administrator rules still apply. The selected
	// root's checks cover registered Locations and mounts below it.
	return reader.ReadEntries(ctx, func(children []os.DirEntry) error {
		rows, infos, err := reader.Observe(ctx, children)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			info := infos[row.Path]
			if !reader.Allowed(info.Name(), info.IsDir()) {
				return excluded(row.Path)
			}
			if err := visit(physicalNode(row.Path, info)); err != nil {
				return err
			}
		}
		return nil
	})
}

// CheckTree refuses changing a directory as a whole when a filesystem is mounted inside it or, where
// administrator rules can exclude entries, when it holds an excluded entry. Its Stat already refused
// a registered Location inside it, and the target stays on the same mount.
func (s *locationTree) CheckTree(ctx context.Context, node, _ treeops.Node) error {
	mounted, err := executor.MountedBelow(filepath.Join(s.location.RootPath, filepath.FromSlash(node.Path)))
	if err != nil {
		return fmt.Errorf("check operation mount boundary failed, %w", err)
	}
	if mounted {
		return usertext.With(fmt.Errorf("operation cannot cross a filesystem boundary: %q", node.Path), "The directory %q contains another file system. Select the items around it, or change it by hand.", node.Path)
	}
	if !s.op.exe.LocationRestricted(s.location) {
		return nil
	}
	return s.checkAccess(ctx, node.Path, 0)
}

// checkAccess applies administrator rules to every entry below a directory by name and type alone.
func (s *locationTree) checkAccess(ctx context.Context, relative string, depth int) error {
	if depth >= entity.MaxPathDepth {
		return fmt.Errorf("operation exceeds %d directory levels", entity.MaxPathDepth)
	}
	reader, err := s.op.exe.PrepareLocationDirectory(s.location, relative)
	if err != nil {
		return err
	}
	return reader.ReadEntries(ctx, func(children []os.DirEntry) error {
		for _, child := range children {
			if !reader.Allowed(child.Name(), child.IsDir()) {
				return excluded(path.Join(relative, child.Name()))
			}
			if !child.IsDir() {
				continue
			}
			if err := s.checkAccess(ctx, path.Join(relative, child.Name()), depth+1); err != nil {
				return err
			}
		}
		return nil
	})
}

// Purge is not a physical primitive: Location Trash content is deleted by hand.
func (s *locationTree) Purge(context.Context, []treeops.Node) error {
	return fmt.Errorf("Location entries cannot be deleted permanently")
}

// SavedContents and Copy are not physical primitives: only Library Files are copied.
func (s *locationTree) SavedContents(context.Context, []treeops.Node) (map[string][]byte, error) {
	return nil, ErrCopyLocation
}

func (s *locationTree) Copy(context.Context, []treeops.Primitive) ([]treeops.Receipt, error) {
	return nil, ErrCopyLocation
}

// Mergeable refuses every pair: a physical file never replaces another, so a taken name always
// moves to the next numbered name.
func (s *locationTree) Mergeable(context.Context, treeops.Node, treeops.Node) (bool, error) {
	return false, nil
}

func (s *locationTree) ResolveChild(ctx context.Context, parent treeops.Node, name string, _ bool) (treeops.Node, error) {
	// The engine supplies a single component; mounted filesystem lookup owns name equivalence.
	if err := entity.ValidatePathComponent(name); err != nil {
		return treeops.Node{}, fmt.Errorf("invalid child name, %w", err)
	}

	// Authorize the literal target even when its planned parent is not present yet.
	relative := name
	if parent.Path != "" {
		relative = parent.Path + "/" + name
	}
	if library.IsLocationTrashPath(relative) {
		return treeops.Node{}, usertext.With(fmt.Errorf("Trash cannot be an operation destination"), "You cannot put items into the Trash this way. Select another destination.")
	}
	absent := treeops.Node{Ref: "path:" + relative, Parent: parent.Ref, Name: name, Path: relative}
	if err := s.op.protectedRange(ctx, s.location, relative, true); err != nil {
		return treeops.Node{}, err
	}
	if !parent.Exists {
		return absent, nil
	}

	// Existing entries retain the physical filesystem's own name-equivalence rules.
	node, err := s.Stat(ctx, absent.Ref)
	if err != nil {
		return treeops.Node{}, err
	}
	if !node.Exists {
		return absent, nil
	}
	return node, nil
}

func (s *locationTree) ApplyPrimitive(ctx context.Context, p treeops.Primitive) (treeops.Receipt, error) {
	// Admission stops pending work; an admitted primitive retains values but cannot be interrupted.
	if err := ctx.Err(); err != nil {
		return treeops.Receipt{}, err
	}
	ctx = context.WithoutCancel(ctx)

	// The shared planner owns recursion; this boundary changes only one actual directory entry.
	kind := entity.FileOperationKind_FILE_OPERATION_KIND_MOVE
	switch p.Kind {
	case treeops.Mkdir:
		kind = entity.FileOperationKind_FILE_OPERATION_KIND_MKDIR
	case treeops.Delete, treeops.RemoveEmpty:
		kind = entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE
	case treeops.Move:
	default:
		return treeops.Receipt{}, fmt.Errorf("unsupported physical primitive")
	}
	item := &Item{ID: p.ID, SourcePath: p.Source.Path, TargetPath: p.Target.Path, Directory: p.Source.Directory,
		UnlinkEmpty: p.Kind == treeops.RemoveEmpty}
	if item.UnlinkEmpty {
		item.TargetPath = ""
	}
	if p.Kind == treeops.Delete {
		target, err := s.trashTarget(ctx, item)
		if err != nil {
			return treeops.Receipt{}, err
		}
		item.TargetPath = target
	}
	if err := s.op.mutate(ctx, s.location, kind, item); err != nil {
		return treeops.Receipt{Node: treeops.Node{Ref: "path:" + item.TargetPath, Path: item.TargetPath},
			Changed: item.PhysicalDone, PublicationPending: item.PhysicalDone}, err
	}

	// The successful syscall establishes the target; a second Stat cannot improve its receipt.
	receipt := treeops.Receipt{Changed: true}
	if !item.UnlinkEmpty {
		parent := path.Dir(item.TargetPath)
		if parent == "." {
			parent = ""
		}
		receipt.Node = treeops.Node{Ref: "path:" + item.TargetPath, Path: item.TargetPath,
			Parent: "path:" + parent, Name: path.Base(item.TargetPath), Exists: true,
			Directory: item.Directory || p.Kind == treeops.Mkdir, Size: p.Source.Size, Deletion: treeops.Recycle}
	}

	// Settle originals after physical success without an unrelated cleanup deadline.
	result := &library.FileOperation{LocationID: s.location.ID,
		Kind: kind, SourcePath: item.SourcePath, TargetPath: item.TargetPath}
	publicationErr := s.op.exe.Lib().PublishFileOperation(ctx, result)
	if publicationErr != nil {
		receipt.PublicationPending = true
		return receipt, usertext.With(fmt.Errorf("physical change completed; Library publication failed: %w", publicationErr), "YATM changed the files on the disk, but it could not update the Library. Do not do this operation again.")
	}
	return receipt, nil
}
