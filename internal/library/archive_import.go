package library

import (
	"bytes"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"gorm.io/gorm"
)

// reportArchiveImport computes what admitting roots reports from the stored facts alone, without
// replaying the admission's writes. Files are the distinct signatures among the selected signed
// copies that no FileVersion holds, and the other signed copies are existing. Directories are the
// logical directories the first copy of each such signature needs, in admission order, that the
// Library does not hold yet; they are resolved once per directory, not per copy.
func reportArchiveImport(tx *gorm.DB, roots []*Position) (*ArchiveImportResult, error) {
	// Count each root's copies and reject the roots the admission rejects.
	result := new(ArchiveImportResult)
	media := make(map[int64]*Media)
	var signed int64
	for _, root := range roots {
		if _, err := loadArchiveImportMedia(tx, media, root); err != nil {
			return nil, err
		}
		if !root.IsDir {
			signed++
			continue
		}
		var counts struct{ Copies, Signed int64 }
		query := archiveDirectoryRange(tx.Model(ModelPosition).Where("media_id = ? AND is_dir = ?", root.MediaID, false), root.Path)
		if err := query.Select("COUNT(*) AS copies, COUNT(signature) AS signed").Scan(&counts).Error; err != nil {
			return nil, fmt.Errorf("count archive directory failed, media_id=%d path=%q, %w", root.MediaID, root.Path, err)
		}
		result.SkippedFiles += counts.Copies - counts.Signed
		signed += counts.Signed
		if counts.Signed == 0 {
			result.SkippedUnsigned++
		}
	}

	// Each new signature becomes one File at its first copy; those copies decide the directories.
	order := newArchiveImportOrder(roots)
	firsts, err := firstArchiveImportCopies(tx, roots, order)
	if err != nil {
		return nil, err
	}
	result.Files, result.ExistingFiles = firsts.files, signed-firsts.files
	plan := &archiveImportPlan{tx: tx, order: order, later: firsts.later}
	tree := newArchiveImportTree(media, firsts.sources)
	if err := plan.resolve(&archiveImportTarget{existing: true, nodes: []*archiveImportNode{tree}}); err != nil {
		return nil, err
	}
	result.Directories = plan.directories
	return result, nil
}

// archiveImportKey places a selected copy in admission order: its root's index, then its path.
type archiveImportKey struct {
	root int
	path string
}

func (k archiveImportKey) before(other archiveImportKey) bool {
	return k.root < other.root || k.root == other.root && k.path < other.path
}

// archiveImportOrder holds each Media's selected path ranges, which never overlap, by their start.
type archiveImportOrder map[int64][]archiveImportRange

// archiveImportRange is a root's paths from low up to high, excluded; an empty high is unbounded.
type archiveImportRange struct {
	low, high string
	root      int
}

func newArchiveImportOrder(roots []*Position) archiveImportOrder {
	order := make(archiveImportOrder)
	for index, root := range roots {
		low, high := root.Path, root.Path+"\x00"
		if root.IsDir {
			low, high = archiveDirectoryBounds(root.Path)
		}
		order[root.MediaID] = append(order[root.MediaID], archiveImportRange{low: low, high: high, root: index})
	}
	for _, ranges := range order {
		sort.Slice(ranges, func(i, j int) bool { return ranges[i].low < ranges[j].low })
	}
	return order
}

// key returns the place of a copy, or false when no root selects it.
func (o archiveImportOrder) key(mediaID int64, copyPath string) (archiveImportKey, bool) {
	ranges := o[mediaID]
	index := sort.Search(len(ranges), func(i int) bool { return ranges[i].low > copyPath }) - 1
	if index < 0 || ranges[index].high != "" && copyPath >= ranges[index].high {
		return archiveImportKey{}, false
	}
	return archiveImportKey{root: ranges[index].root, path: copyPath}, true
}

// archiveImportSelection restricts a Position query to the paths roots select.
func archiveImportSelection(query *gorm.DB, roots []*Position) *gorm.DB {
	terms := make([]string, 0, len(roots))
	var args []any
	var files []int64
	for _, root := range roots {
		if !root.IsDir {
			files = append(files, root.ID)
			continue
		}
		low, high := archiveDirectoryBounds(root.Path)
		if high == "" {
			terms, args = append(terms, "media_id = ?"), append(args, root.MediaID)
			continue
		}
		terms = append(terms, "(media_id = ? AND path >= ? AND path < ?)")
		args = append(args, root.MediaID, low, high)
	}
	if len(files) > 0 {
		terms, args = append(terms, "id IN ?"), append(args, files)
	}
	return query.Where("("+strings.Join(terms, " OR ")+")", args...)
}

// heldContent is the correlated condition that a FileVersion holds a Position's signature.
func heldContent(tx *gorm.DB) *gorm.DB {
	return tx.Model(&FileVersion{}).Select("1").Where("file_versions.signature = positions.signature")
}

// archiveImportFirsts describes the first selected copy, in admission order, of every signature no
// FileVersion holds: how many there are, the earliest one directly inside each Media directory,
// and the other selected copies of those signatures, which the admission counts as existing.
type archiveImportFirsts struct {
	files   int64
	sources map[archiveImportSource]archiveImportKey
	later   map[int64]bool
}

// archiveImportSource is a Media directory by its stored parent path, empty for the Media's root.
type archiveImportSource struct {
	mediaID int64
	parent  string
}

func firstArchiveImportCopies(tx *gorm.DB, roots []*Position, order archiveImportOrder) (*archiveImportFirsts, error) {
	// Read the new content grouped by signature, so each group's first copy is found in one pass.
	rows, err := archiveImportSelection(tx.Model(ModelPosition), roots).Select("id", "media_id", "path", "signature").
		Where("is_dir = ? AND signature IS NOT NULL AND NOT EXISTS (?)", false, heldContent(tx)).Order("signature").Rows()
	if err != nil {
		return nil, fmt.Errorf("list new archive content failed, %w", err)
	}
	defer rows.Close()

	type selected struct {
		id, mediaID int64
		key         archiveImportKey
	}
	firsts := &archiveImportFirsts{sources: make(map[archiveImportSource]archiveImportKey), later: make(map[int64]bool)}
	var signature []byte
	var first selected
	settle := func() {
		firsts.files++
		source := archiveImportSource{mediaID: first.mediaID, parent: positionParentPath(first.key.path)}
		if earliest, ok := firsts.sources[source]; !ok || first.key.before(earliest) {
			firsts.sources[source] = first.key
		}
	}
	for rows.Next() {
		var copy selected
		var copyPath string
		var copySignature []byte
		if err := rows.Scan(&copy.id, &copy.mediaID, &copyPath, &copySignature); err != nil {
			return nil, fmt.Errorf("read new archive content failed, %w", err)
		}
		copy.key, _ = order.key(copy.mediaID, copyPath)
		switch {
		case signature == nil || !bytes.Equal(copySignature, signature):
			if signature != nil {
				settle()
			}
			signature, first = copySignature, copy
		case copy.key.before(first.key):
			firsts.later[first.id] = true
			first = copy
		default:
			firsts.later[copy.id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read new archive content failed, %w", err)
	}
	if signature != nil {
		settle()
	}
	return firsts, nil
}

// archiveImportNode is a logical directory as requested, before naming resolves it: the place of
// a Media directory under Unforged/<Media identity>/, or one of its ancestors.
type archiveImportNode struct {
	children map[string]*archiveImportNode
	// sources are the Media directories whose first copies lie directly here.
	sources []archiveImportSource
	// first is the earliest first copy beneath, where the admission first resolves this name.
	first archiveImportKey
}

func newArchiveImportTree(media map[int64]*Media, sources map[archiveImportSource]archiveImportKey) *archiveImportNode {
	tree := new(archiveImportNode)
	for source, key := range sources {
		node := tree
		for _, name := range strings.Split(path.Join("Unforged", media[source.mediaID].Identity, source.parent), "/") {
			child := node.children[name]
			switch {
			case child == nil:
				if node.children == nil {
					node.children = make(map[string]*archiveImportNode)
				}
				child = &archiveImportNode{first: key}
				node.children[name] = child
			case key.before(child.first):
				child.first = key
			}
			node = child
		}
		node.sources = append(node.sources, source)
	}
	return tree
}

// archiveImportTarget is the logical directory that requested ones resolve to: an existing
// directory, by ID (zero for the Library root), or one the admission creates.
type archiveImportTarget struct {
	id       int64
	existing bool
	nodes    []*archiveImportNode
}

// archiveImportEntry is a requested subdirectory, placed at its earliest first copy, or a new File.
type archiveImportEntry struct {
	name  string
	first archiveImportKey
	// nodes are the requested directories of this name; nil for a File.
	nodes []*archiveImportNode
}

// archiveImportPlan resolves requested directories the way the admission names them and counts
// those it creates.
type archiveImportPlan struct {
	tx          *gorm.DB
	order       archiveImportOrder
	later       map[int64]bool
	directories int64
}

// resolve counts the directories the admission creates beneath target.
//
// The admission names a directory with the first numbered candidate that no non-directory holds,
// reusing a directory of that name, and a File with the first candidate nothing holds. Names it
// takes earlier in the same directory therefore can change which directories it creates: under a
// held File "a", Media directories "a" and "a.1" both resolve to one directory "a.1", and a File
// numbered "f.1" moves a later directory "f.1" to "f.2", which may already exist. A collision needs
// a directory that already exists, or one that several requested directories, or several Media
// directories of one requested path, feed. A new directory fed by one Media directory holds only
// that directory's entries, whose names differ because a Media's paths form one tree, so each
// requested subdirectory is new under its own name. Every other directory replays its entries.
func (p *archiveImportPlan) resolve(target *archiveImportTarget) error {
	if !target.existing && len(target.nodes) == 1 && len(target.nodes[0].sources) <= 1 {
		for _, child := range target.nodes[0].children {
			p.directories++
			if err := p.resolve(&archiveImportTarget{nodes: []*archiveImportNode{child}}); err != nil {
				return err
			}
		}
		return nil
	}
	return p.replay(target)
}

// replay names target's entries in admission order against what the Library holds and what earlier
// entries took: the requested subdirectories, each at its earliest first copy, and the new Files of
// the Media directories that feed it.
func (p *archiveImportPlan) replay(target *archiveImportTarget) error {
	var entries []archiveImportEntry
	directories := make(map[string]int)
	for _, node := range target.nodes {
		for name, child := range node.children {
			index, ok := directories[name]
			if !ok {
				directories[name] = len(entries)
				entries = append(entries, archiveImportEntry{name: name, first: child.first, nodes: []*archiveImportNode{child}})
				continue
			}
			entry := &entries[index]
			entry.nodes = append(entry.nodes, child)
			if child.first.before(entry.first) {
				entry.first = child.first
			}
		}
	}
	for _, node := range target.nodes {
		for _, source := range node.sources {
			files, err := p.newFiles(source)
			if err != nil {
				return err
			}
			entries = append(entries, files...)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].first.before(entries[j].first) })

	// A nil value marks a name a File took.
	named := make(map[string]*archiveImportTarget)
	var resolved []*archiveImportTarget
	for _, entry := range entries {
		directory := entry.nodes != nil
		var reused *archiveImportTarget
		name, err := entity.ResolveName(entry.name, func(candidate string) (bool, error) {
			if held, ok := named[candidate]; ok {
				if directory && held != nil {
					reused = held
					return false, nil
				}
				return true, nil
			}
			if !target.existing {
				return false, nil
			}
			stored, err := storedChild(p.tx, target.id, candidate)
			if err != nil || stored == nil {
				return false, err
			}
			if directory && stored.Kind == entity.FileKind_FILE_KIND_DIRECTORY {
				reused = &archiveImportTarget{id: stored.ID, existing: true}
				return false, nil
			}
			return true, nil
		})
		if err != nil {
			return err
		}
		if !directory {
			named[name] = nil
			continue
		}
		if reused == nil {
			p.directories++
			reused = new(archiveImportTarget)
		}
		if _, ok := named[name]; !ok {
			named[name] = reused
			resolved = append(resolved, reused)
		}
		reused.nodes = append(reused.nodes, entry.nodes...)
	}
	for _, next := range resolved {
		if err := p.resolve(next); err != nil {
			return err
		}
	}
	return nil
}

// newFiles lists the selected first copies directly inside a Media directory as File entries. The
// path order reads them along the directory index.
func (p *archiveImportPlan) newFiles(source archiveImportSource) ([]archiveImportEntry, error) {
	rows, err := p.tx.Model(ModelPosition).Select("id", "path").
		Where("media_id = ? AND parent_path = ? AND is_dir = ? AND signature IS NOT NULL AND NOT EXISTS (?)",
			source.mediaID, source.parent, false, heldContent(p.tx)).Order("path").Rows()
	if err != nil {
		return nil, fmt.Errorf("list new archive content failed, media_id=%d path=%q, %w", source.mediaID, source.parent, err)
	}
	defer rows.Close()
	var entries []archiveImportEntry
	for rows.Next() {
		var id int64
		var copyPath string
		if err := rows.Scan(&id, &copyPath); err != nil {
			return nil, fmt.Errorf("read new archive content failed, %w", err)
		}
		key, selected := p.order.key(source.mediaID, copyPath)
		if !selected || p.later[id] {
			continue
		}
		entries = append(entries, archiveImportEntry{name: path.Base(copyPath), first: key})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read new archive content failed, %w", err)
	}
	return entries, nil
}
