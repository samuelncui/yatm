package treeops

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/usertext"
	"gorm.io/gorm"
)

// Prepare freezes every selected root before changing either storage namespace.
func (e *Engine) Prepare(ctx context.Context, request Request) error {
	sources, selected, err := e.sources(ctx, request)
	if err != nil {
		return err
	}
	var destination Node
	if request.Kind != Delete {
		destination, err = e.store.Stat(ctx, request.Destination)
		if err != nil {
			return err
		}
		if !destination.Exists || !destination.Directory {
			return usertext.With(fmt.Errorf("destination is not a directory"), "The destination is not a directory. Select a directory.")
		}
	}
	if request.Kind == Mkdir {
		sources = []Node{{}}
	}

	// Each root owns its preflight outcome; failed plans are never executed.
	for _, source := range sources {
		root, err := e.root(ctx, source, selected)
		if err != nil {
			return err
		}
		if root == nil {
			continue
		}
		// The disposable manifest commits each root's plan once, not once per planned entry; a
		// failed plan leaves none of its steps.
		err = e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			planner := *e
			planner.db = tx
			return planner.planRoot(ctx, root, request, destination, selected)
		})
		if err != nil {
			// A failed plan is reported as its root's failed entry, never purged.
			root.Error, root.Purge, root.Unsaved, root.Existing = usertext.Describe(err), false, 0, 0
			if err := e.db.WithContext(ctx).Create(&step{RootID: root.ID, Source: root.Source, Target: root.Target, Outcome: Failed, Error: root.Error}).Error; err != nil {
				return err
			}
		} else if !root.Purge && request.Kind != Copy {
			var count int64
			if err := e.db.WithContext(ctx).Model(&step{}).Where("root_id = ?", root.ID).Count(&count).Error; err != nil {
				return err
			}
			if count == 0 {
				if err := e.add(ctx, root.ID, "", root.Source, root.Target); err != nil {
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

// Select records the deduplicated selected roots without planning them, for a report that needs
// only the roots. A selected-only manifest is never run.
func (e *Engine) Select(ctx context.Context, request Request) error {
	sources, selected, err := e.sources(ctx, request)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if _, err := e.root(ctx, source, selected); err != nil {
			return err
		}
	}
	return nil
}

// sources resolves source identity without relying on path spelling.
func (e *Engine) sources(ctx context.Context, request Request) ([]Node, map[string]Node, error) {
	selected := make(map[string]Node, len(request.Sources))
	var sources []Node
	for _, ref := range request.Sources {
		node, err := e.store.Stat(ctx, ref)
		if err != nil {
			return nil, nil, err
		}
		if !node.Exists || node.Parent == "" || node.Protected {
			return nil, nil, usertext.With(fmt.Errorf("source is missing or is a protected root"), "A selected item is missing or is a root directory. Refresh the list. Then select the items again.")
		}
		if _, found := selected[node.Ref]; found {
			continue
		}
		selected[node.Ref] = node
		sources = append(sources, node)
	}
	return sources, selected, nil
}

// root records a source that no other selected source contains; a contained source has no root.
func (e *Engine) root(ctx context.Context, source Node, selected map[string]Node) (*Root, error) {
	covered, err := e.covered(ctx, source.Parent, selected)
	if err != nil || covered {
		return nil, err
	}
	root := &Root{Source: source}
	return root, e.db.WithContext(ctx).Create(root).Error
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

func (e *Engine) planRoot(ctx context.Context, root *Root, request Request, destination Node, selected map[string]Node) error {
	// Reject moving into a selected source before allocating intermediate directories.
	if request.Kind == Delete {
		return e.planDelete(ctx, root)
	}
	if request.Kind == Move || request.Kind == Copy {
		inside, err := e.covered(ctx, destination.Ref, map[string]Node{root.Source.Ref: root.Source})
		if err != nil {
			return err
		}
		if inside {
			return usertext.With(fmt.Errorf("cannot %s a directory into itself", request.Kind), "You cannot put a directory into itself. Select another destination.")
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
		last := index == len(names)-1
		if target.Ref == root.Source.Ref && (request.Kind == Move || request.Kind == Copy) && !last {
			return usertext.With(fmt.Errorf("cannot %s a directory into itself", request.Kind), "You cannot put a directory into itself. Select another destination.")
		}
		if target.Ref == root.Source.Ref && request.Kind == Move {
			root.Target = target
			return nil
		}
		if last && request.Kind == Move {
			root.Target = target
			return e.planMove(ctx, root, root.Source, destination, target, 0, selected)
		}
		if last && request.Kind == Copy {
			root.Target = target
			return e.planCopy(ctx, root, destination, name, selected)
		}
		if target.Exists && !target.Directory {
			return usertext.With(fmt.Errorf("target is not a directory: %q", target.Path), "A file with the name %q exists. Select another name.", target.Path)
		}
		if !target.Exists {
			target.Directory = true
			if err := e.add(ctx, root.ID, Mkdir, Node{}, target); err != nil {
				return err
			}
		}
		destination = target
	}
	root.Target = destination
	return nil
}

func (e *Engine) planMove(ctx context.Context, root *Root, source, parent, target Node, depth int, selected map[string]Node) error {
	// A taken leaf name, even one holding identical content, moves to the next numbered name; with
	// MergeFiles, a file merges into the file holding its name instead when the pair qualifies, never
	// into a file the request selects as a source. A directory merges into an existing directory
	// unless the request moves that directory away; its name then counts as taken.
	rootID := root.ID
	taken := target.Exists && (!source.Directory || !target.Directory)
	if !target.Exists {
		var err error
		if taken, err = e.reserved(ctx, target.Ref, 0); err != nil {
			return err
		}
	} else if !taken {
		var err error
		if taken, err = e.movesAway(ctx, root, target, depth, selected); err != nil {
			return err
		}
	}
	_, isSource := selected[target.Ref]
	if taken && !isSource && e.options.MergeFiles && target.Exists && !source.Directory && !target.Directory {
		merge, err := e.mergeable(ctx, source, target)
		if err != nil {
			return err
		}
		if merge {
			return e.add(ctx, rootID, Merge, source, target)
		}
	}
	if taken {
		var err error
		if target, err = e.numbered(ctx, root, parent, target.Name, source.Directory, depth, selected); err != nil {
			return err
		}
		if depth == 0 {
			root.Target = target
		}
	}
	if !source.Directory {
		return e.add(ctx, rootID, Move, source, target)
	}

	// The store checks the selected directory's subtree, which a whole move never enumerates and a
	// merge enumerates only as far as it must place entries.
	if depth == 0 {
		if err := e.store.CheckTree(ctx, source, target); err != nil {
			return err
		}
	}
	if !target.Exists {
		return e.add(ctx, rootID, Move, source, target)
	}

	// An existing target directory is merged page by page.
	if err := e.children(ctx, source, depth, func(child Node) error {
		next, err := e.store.ResolveChild(ctx, target, child.Name, child.Directory)
		if err != nil {
			return err
		}
		return e.planMove(ctx, root, child, target, next, depth+1, selected)
	}); err != nil {
		return err
	}
	return e.add(ctx, rootID, RemoveEmpty, source, target)
}

// numbered resolves the first of name and its numbered forms that is free under parent and not the
// target of a planned step. A directory source also accepts an existing directory, which it merges
// into, unless the request moves that directory away.
func (e *Engine) numbered(ctx context.Context, root *Root, parent Node, name string, directory bool, depth int, selected map[string]Node) (Node, error) {
	var free Node
	if _, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		node, err := e.store.ResolveChild(ctx, parent, candidate, directory)
		if err != nil {
			return false, err
		}
		if node.Exists {
			if !directory || !node.Directory {
				return true, nil
			}
			moves, err := e.movesAway(ctx, root, node, depth, selected)
			if err != nil || moves {
				return moves, err
			}
			free = node
			return false, nil
		}
		free = node
		return e.reserved(ctx, node.Ref, 0)
	}); err != nil {
		return Node{}, err
	}
	return free, nil
}

// movesAway reports whether the request moves the existing directory at node, met at depth below the
// planned root's target, away from its path, so that nothing may merge into it. The root being
// planned moves, and so does every other selected source met below the first level that no selected
// source contains. A selected source at the first level is already in the destination and stays; a
// replacement name comes with one source, so only the planned root is selected then. A source that
// another selected source contains stays as well: the planner descends only into directories that
// stay, and a source that contains the destination is never moved.
func (e *Engine) movesAway(ctx context.Context, root *Root, node Node, depth int, selected map[string]Node) (bool, error) {
	if _, found := selected[node.Ref]; !found {
		return false, nil
	}
	if node.Ref == root.Source.Ref {
		return true, nil
	}
	if depth == 0 {
		return false, nil
	}
	contained, err := e.covered(ctx, node.Parent, selected)
	return !contained, err
}

// mergeable reports whether source may merge into the existing file at target. A file another
// selected source already plans for is taken like a planned name, so one file receives at most one
// merge per request; otherwise the store decides.
func (e *Engine) mergeable(ctx context.Context, source, target Node) (bool, error) {
	planned, err := e.reserved(ctx, target.Ref, 0)
	if err != nil || planned {
		return false, err
	}
	return e.store.Mergeable(ctx, source, target)
}

// reserved reports whether a planned step of any root other than except already targets ref; root
// IDs start at 1, so except 0 matches every root.
func (e *Engine) reserved(ctx context.Context, ref string, except int64) (bool, error) {
	var count int64
	err := e.db.WithContext(ctx).Model(&step{}).Where("root_id <> ? AND target_ref = ?", except, ref).Count(&count).Error
	return count != 0, err
}

func (e *Engine) planDelete(ctx context.Context, root *Root) error {
	// Recycle executes one native move of the selected entry as it is.
	source := root.Source
	if source.Deletion == Recycle {
		if source.Directory {
			if err := e.store.CheckTree(ctx, source, Node{}); err != nil {
				return err
			}
		}
		return e.add(ctx, root.ID, Delete, source, Node{})
	}

	// Permanent removal is explicit and applies only to entries that may be purged.
	if (source.Deletion == Purge) != e.options.Purge {
		if e.options.Purge {
			return usertext.With(fmt.Errorf("the permanent option applies only to entries inside Trash"), "You can delete permanently only items in the Trash. Delete again without the permanent option.")
		}
		return usertext.With(fmt.Errorf("deleting from Trash is permanent; use the permanent option to delete these entries"), "You can only delete items in the Trash permanently. Delete again with the permanent option.")
	}

	// Logical deletion detaches one identity. A Purge root is removed children first as the run
	// walks it, so a large subtree costs no planned entry.
	if source.Deletion != Purge {
		return e.add(ctx, root.ID, Delete, source, Node{})
	}
	root.Purge = true
	return nil
}

// purgeTree visits source and its subtree, descendants before their directory.
func (e *Engine) purgeTree(ctx context.Context, source Node, depth int, visit func(Node) error) error {
	if source.Directory {
		if err := e.children(ctx, source, depth, func(child Node) error { return e.purgeTree(ctx, child, depth+1, visit) }); err != nil {
			return err
		}
	}
	return visit(source)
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

func (e *Engine) add(ctx context.Context, rootID int64, kind Kind, source, target Node) error {
	// Reserve complete target slots across roots before any physical mutation begins. A step without
	// a kind leaves its source in place and claims no slot, so another root may merge into that source.
	// Copied directories of one name merge into one target, so they share its slot.
	shared := kind == Copy && source.Directory
	if target.Ref != "" && kind != RemoveEmpty && kind != "" && !shared {
		conflict, err := e.reserved(ctx, target.Ref, rootID)
		if err != nil {
			return err
		}
		if conflict {
			return usertext.With(fmt.Errorf("selected targets conflict: %q", target.Path), "Two selected items get the same destination %q. Do the operation on one of them first.", target.Path)
		}
	}
	return e.db.WithContext(ctx).Create(&step{RootID: rootID, Kind: kind, Source: source, Target: target, TargetRef: target.Ref, Size: source.Size}).Error
}
