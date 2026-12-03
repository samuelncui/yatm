package treeops

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
)

// Prepare freezes every selected root before changing either storage namespace.
func (e *Engine) Prepare(ctx context.Context, request Request) error {
	// Resolve source identity and overlapping ancestors without relying on path spelling.
	selected := make(map[string]Node, len(request.Sources))
	var sources []Node
	for _, ref := range request.Sources {
		node, err := e.store.Stat(ctx, ref)
		if err != nil {
			return err
		}
		if !node.Exists || node.Parent == "" || node.Protected {
			return fmt.Errorf("source is missing or is a protected root")
		}
		if _, found := selected[node.Ref]; found {
			continue
		}
		selected[node.Ref] = node
		sources = append(sources, node)
	}
	var destination Node
	if request.Kind != Delete {
		var err error
		destination, err = e.store.Stat(ctx, request.Destination)
		if err != nil {
			return err
		}
		if !destination.Exists || !destination.Directory {
			return fmt.Errorf("destination is not a directory")
		}
	}
	if request.Kind == Mkdir {
		sources = []Node{{}}
	}

	// Each root owns its preflight outcome; failed plans are never executed.
	for _, source := range sources {
		covered, err := e.covered(ctx, source.Parent, selected)
		if err != nil {
			return err
		}
		if covered {
			continue
		}
		root := &Root{Source: source}
		if err := e.db.WithContext(ctx).Create(root).Error; err != nil {
			return err
		}
		err = e.planRoot(ctx, root, request, destination)
		if err != nil {
			root.Error = err.Error()
			if err := e.db.WithContext(ctx).Where("root_id = ?", root.ID).Delete(&step{}).Error; err != nil {
				return err
			}
			if err := e.db.WithContext(ctx).Create(&step{RootID: root.ID, Source: root.Source, Target: root.Target, Outcome: Failed, Error: root.Error}).Error; err != nil {
				return err
			}
		} else {
			var count int64
			if err := e.db.WithContext(ctx).Model(&step{}).Where("root_id = ? AND check_only = ?", root.ID, false).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				if err := e.add(ctx, root.ID, "", root.Source, root.Target, false); err != nil {
					return err
				}
			}
		}
		if err := e.db.WithContext(ctx).Save(root).Error; err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) covered(ctx context.Context, parent string, selected map[string]Node) (bool, error) {
	seen := make(map[string]struct{})
	for parent != "" {
		if _, found := selected[parent]; found {
			return true, nil
		}
		if _, found := seen[parent]; found {
			return false, fmt.Errorf("directory ancestry contains a cycle")
		}
		if len(seen) >= 256 {
			return false, fmt.Errorf("directory ancestry exceeds 256 levels")
		}
		seen[parent] = struct{}{}
		node, err := e.store.Stat(ctx, parent)
		if err != nil {
			return false, err
		}
		parent = node.Parent
	}
	return false, nil
}

func (e *Engine) planRoot(ctx context.Context, root *Root, request Request, destination Node) error {
	// Reject moving into a selected source before allocating intermediate directories.
	if request.Kind == Delete {
		return e.planDelete(ctx, root.ID, root.Source, 0)
	}
	if request.Kind == Move {
		inside, err := e.covered(ctx, destination.Ref, map[string]Node{root.Source.Ref: root.Source})
		if err != nil {
			return err
		}
		if inside {
			return fmt.Errorf("cannot move a directory into itself")
		}
	}

	// An implicit basename is already a provider name; shortcut parsing must not trim it.
	names := []string{root.Source.Name}
	if request.Name != "" || request.Kind == Mkdir {
		var err error
		names, err = relativeNames(request.Name, request.Kind == Mkdir)
		if err != nil {
			return err
		}
	}
	if len(names) == 0 {
		root.Target = destination
		return nil
	}

	// Resolve target names through the provider, including case and virtual-directory semantics.
	for index, name := range names {
		directory := request.Kind == Mkdir || index < len(names)-1 || root.Source.Directory
		target, err := e.store.ResolveChild(ctx, destination, name, directory)
		if err != nil {
			return err
		}
		if target.Ref == root.Source.Ref && request.Kind == Move {
			if index != len(names)-1 {
				return fmt.Errorf("cannot move a directory into itself")
			}
			root.Target = target
			return nil
		}
		if index == len(names)-1 && request.Kind == Move {
			root.Target = target
			return e.planMove(ctx, root, root.Source, destination, target, 0)
		}
		if target.Exists && !target.Directory {
			return fmt.Errorf("target is not a directory: %q", target.Path)
		}
		if !target.Exists {
			target.Directory = true
			if err := e.add(ctx, root.ID, Mkdir, Node{}, target, false); err != nil {
				return err
			}
		}
		destination = target
	}
	root.Target = destination
	return nil
}

func (e *Engine) planMove(ctx context.Context, root *Root, source, parent, target Node, depth int) error {
	// A taken leaf name, even one holding identical content, moves to the next numbered name.
	rootID := root.ID
	taken := target.Exists && (!source.Directory || !target.Directory)
	if !target.Exists {
		var err error
		if taken, err = e.reserved(ctx, target.Ref, 0); err != nil {
			return err
		}
	}
	if taken {
		var err error
		if target, err = e.numbered(ctx, parent, target.Name, source.Directory); err != nil {
			return err
		}
		if depth == 0 {
			root.Target = target
		}
	}
	if !source.Directory {
		return e.add(ctx, rootID, Move, source, target, false)
	}
	if !target.Exists {
		if err := e.observeTree(ctx, rootID, source, depth); err != nil {
			return err
		}
		return e.add(ctx, rootID, Move, source, target, false)
	}

	// An existing target directory is merged page by page.
	if err := e.children(ctx, source, depth, func(child Node) error {
		next, err := e.store.ResolveChild(ctx, target, child.Name, child.Directory)
		if err != nil {
			return err
		}
		return e.planMove(ctx, root, child, target, next, depth+1)
	}); err != nil {
		return err
	}
	return e.add(ctx, rootID, RemoveEmpty, source, target, false)
}

// numbered resolves the first of name and its numbered forms that is free under parent and not the
// target of a planned step. A directory source also accepts an existing directory, which it merges into.
func (e *Engine) numbered(ctx context.Context, parent Node, name string, directory bool) (Node, error) {
	var free Node
	if _, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		node, err := e.store.ResolveChild(ctx, parent, candidate, directory)
		if err != nil {
			return false, err
		}
		if node.Exists {
			if directory && node.Directory {
				free = node
				return false, nil
			}
			return true, nil
		}
		free = node
		return e.reserved(ctx, node.Ref, 0)
	}); err != nil {
		return Node{}, err
	}
	return free, nil
}

// reserved reports whether a planned step of any root other than except already targets ref; root
// IDs start at 1, so except 0 matches every root.
func (e *Engine) reserved(ctx context.Context, ref string, except int64) (bool, error) {
	var count int64
	err := e.db.WithContext(ctx).Model(&step{}).Where("root_id <> ? AND check_only = ? AND target_ref = ?", except, false, ref).Count(&count).Error
	return count != 0, err
}

func (e *Engine) planDelete(ctx context.Context, rootID int64, source Node, depth int) error {
	// Recycle validates the complete physical scope but executes one native move.
	if source.Deletion == Recycle {
		if err := e.observeTree(ctx, rootID, source, depth); err != nil {
			return err
		}
		return e.add(ctx, rootID, Delete, source, Node{}, false)
	}

	// Permanent removal is explicit and applies only to entries that may be purged.
	if (source.Deletion == Purge) != e.options.Purge {
		if e.options.Purge {
			return fmt.Errorf("the permanent option applies only to entries inside Trash")
		}
		return fmt.Errorf("deleting from Trash is permanent; use the permanent option to delete these entries")
	}

	// Logical deletion detaches one identity; anything else is removed children first.
	if source.Deletion == Detach {
		return e.add(ctx, rootID, Delete, source, Node{}, false)
	}
	if source.Directory {
		if err := e.children(ctx, source, depth, func(child Node) error { return e.planDelete(ctx, rootID, child, depth+1) }); err != nil {
			return err
		}
	}
	return e.add(ctx, rootID, Delete, source, Node{}, false)
}

func (e *Engine) observeTree(ctx context.Context, rootID int64, source Node, depth int) error {
	if err := e.add(ctx, rootID, "", source, Node{}, true); err != nil {
		return err
	}
	if !source.Directory {
		return nil
	}
	return e.children(ctx, source, depth, func(child Node) error { return e.observeTree(ctx, rootID, child, depth+1) })
}

func (e *Engine) children(ctx context.Context, source Node, depth int, use func(Node) error) error {
	// Bound both retained directory pages and stack depth.
	if depth >= 256 {
		return fmt.Errorf("operation exceeds 256 directory levels")
	}
	return e.store.WalkChildren(ctx, source, func(child Node) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return use(child)
	})
}

func (e *Engine) add(ctx context.Context, rootID int64, kind Kind, source, target Node, checkOnly bool) error {
	// Reserve complete target slots across roots before any physical mutation begins.
	if target.Ref != "" && kind != RemoveEmpty {
		conflict, err := e.reserved(ctx, target.Ref, rootID)
		if err != nil {
			return err
		}
		if conflict {
			return fmt.Errorf("selected targets conflict: %q", target.Path)
		}
	}
	return e.db.WithContext(ctx).Create(&step{RootID: rootID, Kind: kind, Source: source, Target: target, TargetRef: target.Ref, CheckOnly: checkOnly, Size: source.Size}).Error
}
