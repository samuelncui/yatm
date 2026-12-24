// Package treeops owns file organization independently of a storage provider.
package treeops

import (
	"context"
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

const PageSize = 128

// Node references belong to the provider; Path is only a display value.
// Absent destination nodes have a usable Ref without pretending to have identity.
type Node struct {
	Ref, Parent, Name, Path string
	Directory, Exists       bool
	Protected               bool
	Deletion                Deletion
	FileID, Size            int64
	// Content identifies the saved content a Copy gives a new file; the engine reads it from the
	// store while planning a Copy and it is empty otherwise, and for a file without saved content.
	Content []byte
}

type Kind string

// Deletion expresses the provider's retention contract; traversal remains shared.
type Deletion string

const (
	Detach  Deletion = "detach"
	Purge   Deletion = "purge"
	Recycle Deletion = "recycle"
)

const (
	Move        Kind = "move"
	Mkdir       Kind = "mkdir"
	Delete      Kind = "delete"
	RemoveEmpty Kind = "remove_empty"
	// Merge folds a file into the existing file at its target and removes the source.
	Merge Kind = "merge"
	// Copy makes the target from the source, which stays: a new file with its saved content and
	// annotations, or a directory, existing or new, that takes its annotations.
	Copy Kind = "copy"
)

// Primitive performs one guarded change, never a recursive merge or traversal.
type Primitive struct {
	ID             int64
	Kind           Kind
	Source, Target Node
}

// Receipt describes the side-effect boundary even if metadata publication failed.
type Receipt struct {
	Node               Node
	Changed            bool
	PublicationPending bool
}

// Store implements storage primitives, not organization policy. WalkChildren owns
// its bounded enumeration resources until it returns and propagates visit errors.
// It must not follow symbolic links or perform admission. CheckTree validates the subtree of a
// selected directory that a move to target, or a removal with no target, changes, and that the
// directory may take target; the engine itself
// enumerates only the entries a merge places. Purge deletes Purge entries in one write; the engine
// passes descendants before their directories. Mergeable reports whether a file may merge into the
// existing file holding its target; its Merge primitive applies the same rule again and fails when
// the pair no longer qualifies. SavedContents identifies the saved content of those nodes that are
// files holding some, by Ref. Copy applies Copy primitives in the order given in one write, a
// directory before what it holds, and returns one receipt for each.
type Store interface {
	Stat(context.Context, string) (Node, error)
	WalkChildren(context.Context, Node, func(Node) error) error
	ResolveChild(context.Context, Node, string, bool) (Node, error)
	CheckTree(ctx context.Context, source, target Node) error
	ApplyPrimitive(context.Context, Primitive) (Receipt, error)
	Purge(context.Context, []Node) error
	Mergeable(ctx context.Context, source, target Node) (bool, error)
	SavedContents(context.Context, []Node) (map[string][]byte, error)
	Copy(context.Context, []Primitive) ([]Receipt, error)
}

// Options describe unavoidable storage semantics, not alternative algorithms.
type Options struct {
	// Purge permits deleting Purge nodes and permits nothing else.
	Purge bool
	// MergeFiles merges a moved file into the file holding its target name, when the store allows
	// the pair, instead of moving it to the next numbered name.
	MergeFiles bool
}

type Request struct {
	Kind        Kind
	Sources     []string
	Destination string
	Name        string
}

// Root is one deduplicated selection; its planned primitives remain in the manifest. A Purge root
// plans none: the run deletes its subtree as it walks it.
type Root struct {
	ID     int64 `gorm:"primaryKey"`
	Source Node  `gorm:"serializer:json;type:blob"`
	Target Node  `gorm:"serializer:json;type:blob"`
	Error  string
	Purge  bool
	// Unsaved counts the files a Copy leaves out because they have no saved content, and Existing
	// those it leaves alone because the destination already holds their content under that name.
	Unsaved, Existing int64
}

type step struct {
	ID        int64 `gorm:"primaryKey"`
	RootID    int64 `gorm:"index"`
	Kind      Kind
	Source    Node `gorm:"serializer:json;type:blob"`
	Target    Node `gorm:"serializer:json;type:blob"`
	Size      int64
	TargetRef string `gorm:"index"`
	Outcome   string
	Error     string
	Result    Node `gorm:"serializer:json;type:blob"`
}

// Result describes a settled primitive or explicitly unprocessed planned entry.
type Result struct {
	ID             int64
	Source, Target Node
	FileID         int64
	Outcome, Error string
}

const (
	Succeeded          = "succeeded"
	Failed             = "failed"
	PublicationPending = "publication_pending"
	Unprocessed        = "unprocessed"
)

// Engine keeps the bounded temporary manifest outside either source namespace. Each primitive,
// or each batch of Purge entries, commits on its own: an interrupted run keeps what settled, and a
// repeated request plans and continues from the current state.
type Engine struct {
	db      *gorm.DB
	store   Store
	options Options
}

func New(ctx context.Context, db *gorm.DB, store Store, options Options) (*Engine, error) {
	if err := db.WithContext(ctx).AutoMigrate(&Root{}, &step{}); err != nil {
		return nil, fmt.Errorf("create organization manifest failed, %w", err)
	}
	return &Engine{db: db, store: store, options: options}, nil
}

// relativeNames parses the shared relative-path shortcut, never a provider key.
func relativeNames(value string, allowCurrent bool) ([]string, error) {
	// Interpret slash shortcuts without rewriting literal filename text.
	if strings.HasPrefix(value, "/") {
		return nil, fmt.Errorf("name must be a relative path")
	}
	var names []string
	for _, name := range strings.Split(value, "/") {
		if name == "" || name == "." {
			continue
		}
		if err := entity.ValidatePathComponent(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}

	// Bound the authored path after removing only explicit current-directory shortcuts.
	if len(names) == 0 && !allowCurrent {
		return nil, fmt.Errorf("name is empty")
	}
	if len(names) > 256 {
		return nil, fmt.Errorf("relative path exceeds 256 levels")
	}
	return names, nil
}
