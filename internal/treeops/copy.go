package treeops

import (
	"bytes"
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
)

// planCopy plans the copy of the planned root's source to name below parent.
func (e *Engine) planCopy(ctx context.Context, root *Root, parent Node, name string, selected map[string]Node) error {
	sources := []Node{root.Source}
	if err := e.readContents(ctx, sources); err != nil {
		return err
	}
	return e.planCopyNode(ctx, root, sources[0], parent, name, 0, selected)
}

// planCopyNode plans one entry and what it holds. A file without saved content has nothing to copy,
// and one whose content the destination already holds under the name is left alone.
func (e *Engine) planCopyNode(ctx context.Context, root *Root, source, parent Node, name string, depth int, selected map[string]Node) error {
	if !source.Directory && len(source.Content) == 0 {
		root.Unsaved++
		return nil
	}
	target, held, err := e.copyTarget(ctx, source, parent, name, selected)
	if err != nil {
		return err
	}
	if depth == 0 {
		root.Target = target
	}
	if held {
		root.Existing++
		return nil
	}

	// The store checks the selected directory's subtree once, as for a move.
	if depth == 0 && source.Directory {
		if err := e.store.CheckTree(ctx, source, target); err != nil {
			return err
		}
	}
	if err := e.add(ctx, root.ID, Copy, source, target); err != nil {
		return err
	}
	if !source.Directory {
		return nil
	}

	// The children are planned a page at a time, so that the store reads their saved content in
	// pages too.
	page := make([]Node, 0, PageSize)
	plan := func() error {
		if err := e.readContents(ctx, page); err != nil {
			return err
		}
		for _, child := range page {
			if err := e.planCopyNode(ctx, root, child, target, child.Name, depth+1, selected); err != nil {
				return err
			}
		}
		page = page[:0]
		return nil
	}
	if err := e.children(ctx, source, depth, func(child Node) error {
		if page = append(page, child); len(page) < PageSize {
			return nil
		}
		return plan()
	}); err != nil {
		return err
	}
	return plan()
}

func (e *Engine) readContents(ctx context.Context, nodes []Node) error {
	contents, err := e.store.SavedContents(ctx, nodes)
	if err != nil {
		return err
	}
	for index := range nodes {
		nodes[index].Content = contents[nodes[index].Ref]
	}
	return nil
}

// copyTarget walks name and its numbered forms under parent and returns the first that the source may
// be copied to, or with held true the first whose stored file already holds its content, so that
// repeating a copy adds nothing twice; an interrupted run of equal files under one name is therefore
// finished with one of them. A directory merges into a directory that exists or that the plan creates,
// but never into a selected source; a file never replaces anything.
func (e *Engine) copyTarget(ctx context.Context, source, parent Node, name string, selected map[string]Node) (target Node, held bool, returnErr error) {
	if _, err := entity.ResolveName(name, func(candidate string) (bool, error) {
		node, err := e.store.ResolveChild(ctx, parent, candidate, source.Directory)
		if err != nil {
			return false, err
		}
		target = node
		var taken bool
		taken, held, err = e.copyTaken(ctx, source, node, selected)
		return taken, err
	}); err != nil {
		return Node{}, false, fmt.Errorf("resolve copy target failed, name=%q, %w", name, err)
	}
	return target, held, nil
}

// copyTaken reports whether node's name is unavailable to a copy of source, or whether the stored
// file there already holds its content.
func (e *Engine) copyTaken(ctx context.Context, source, node Node, selected map[string]Node) (taken, held bool, err error) {
	_, isSelected := selected[node.Ref]
	if node.Exists && source.Directory {
		return !node.Directory || isSelected, false, nil
	}
	if node.Exists {
		if node.Directory || node.Ref == source.Ref {
			return true, false, nil
		}
		existing := []Node{node}
		if err := e.readContents(ctx, existing); err != nil {
			return false, false, err
		}
		held = bytes.Equal(existing[0].Content, source.Content)
		return !held, held, nil
	}

	// A name that a planned step claims is free only to a directory merging into a planned directory.
	var planned step
	if err := e.db.WithContext(ctx).Where("target_ref = ?", node.Ref).Limit(1).Find(&planned).Error; err != nil {
		return false, false, err
	}
	shared := source.Directory && planned.Source.Directory
	return planned.ID != 0 && !shared, false, nil
}

// Skipped sums, over the planned roots, the files a Copy leaves out for having no saved content and
// those it leaves alone because the destination already holds them.
func (e *Engine) Skipped(ctx context.Context) (unsaved, existing int64, err error) {
	roots, err := e.Roots(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, root := range roots {
		unsaved, existing = unsaved+root.Unsaved, existing+root.Existing
	}
	return unsaved, existing, nil
}
