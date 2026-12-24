package treeops

import (
	"context"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"testing"

	"github.com/samuelncui/yatm/internal/resource"
	"github.com/stretchr/testify/require"
)

// The fake stores flat object keys. Directory rows are virtual prefix observations,
// their IDs are not inode numbers.
type objectStore struct {
	nodes map[string]Node
}

func objectRef(key string, directory bool) string {
	if directory {
		return "prefix:" + key
	}
	return "object:" + key
}

func (s *objectStore) add(key string, directory bool) Node {
	parent := path.Dir(key)
	if parent == "." {
		parent = ""
	}
	node := Node{Ref: objectRef(key, directory), Parent: objectRef(parent, true), Name: path.Base(key), Path: key,
		Directory: directory, Exists: true}
	if key == "" {
		node.Parent = ""
	}
	s.nodes[node.Ref] = node
	return node
}

func (s *objectStore) Stat(_ context.Context, ref string) (Node, error) { return s.nodes[ref], nil }

func (s *objectStore) WalkChildren(ctx context.Context, node Node, visit func(Node) error) error {
	// Tiny provider pages preserve opaque references without assuming one complete listing.
	var cursor string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var refs []string
		for ref, candidate := range s.nodes {
			if candidate.Parent == node.Ref && ref > cursor {
				refs = append(refs, ref)
			}
		}
		sort.Strings(refs)
		if len(refs) > 2 {
			refs = refs[:2]
		}
		for _, ref := range refs {
			if err := visit(s.nodes[ref]); err != nil {
				return err
			}
		}
		if len(refs) < 2 {
			return nil
		}
		cursor = refs[len(refs)-1]
	}
}

func (s *objectStore) ResolveChild(_ context.Context, parent Node, name string, directory bool) (Node, error) {
	key := name
	if parent.Path != "" {
		key = parent.Path + "/" + name
	}
	ref := objectRef(key, directory)
	if existing, found := s.nodes[ref]; found {
		return existing, nil
	}
	return Node{Ref: ref, Parent: parent.Ref, Name: name, Path: key, Directory: directory}, nil
}

func (s *objectStore) CheckTree(context.Context, Node, Node) error { return nil }

func (s *objectStore) Mergeable(context.Context, Node, Node) (bool, error) { return false, nil }

func (s *objectStore) Purge(_ context.Context, nodes []Node) error {
	for _, node := range nodes {
		delete(s.nodes, node.Ref)
	}
	return nil
}

func (s *objectStore) ApplyPrimitive(_ context.Context, p Primitive) (Receipt, error) {
	// A fake conditional write fails if a concurrent object appears; it never overwrites.
	if p.Kind == Move || p.Kind == Mkdir {
		if _, found := s.nodes[p.Target.Ref]; found {
			return Receipt{}, fmt.Errorf("conditional target conflict")
		}
	}
	if p.Kind == RemoveEmpty {
		for _, child := range s.nodes {
			if child.Parent == p.Source.Ref {
				return Receipt{}, fmt.Errorf("prefix is not empty")
			}
		}
		delete(s.nodes, p.Source.Ref)
		return Receipt{Changed: true, Node: s.nodes[p.Target.Ref]}, nil
	}
	if p.Kind == Delete {
		delete(s.nodes, p.Source.Ref)
		return Receipt{Changed: true}, nil
	}

	// The single-object move represents a copy followed by source deletion.
	target := p.Target
	target.Exists = true
	s.nodes[target.Ref] = target
	if p.Kind == Move {
		delete(s.nodes, p.Source.Ref)
	}
	return Receipt{Node: target, Changed: true}, nil
}

func objectEngine(t *testing.T, store *objectStore) *Engine {
	t.Helper()
	db, err := resource.OpenSQLite(filepath.Join(t.TempDir(), "plan.db"))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	engine, err := New(context.Background(), db, store, Options{})
	require.NoError(t, err)
	return engine
}

func (s *objectStore) SavedContents(context.Context, []Node) (map[string][]byte, error) {
	return nil, fmt.Errorf("objects have no saved content")
}

func (s *objectStore) Copy(context.Context, []Primitive) ([]Receipt, error) {
	return nil, fmt.Errorf("objects cannot be copied")
}
