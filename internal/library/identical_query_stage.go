package library

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"gorm.io/gorm"
)

// identicalGroups are the Files that share content with another one, in ID order, each with the place of a File
// of its group; the lowest File of a group stands for it. It takes twelve bytes for each File.
type identicalGroups struct {
	files  []int64
	places []int32
}

// newIdenticalGroups joins the two Files of every link.
func newIdenticalGroups(links [][2]int64) *identicalGroups {
	files := make([]int64, 0, 2*len(links))
	for _, link := range links {
		files = append(files, link[0], link[1])
	}
	slices.Sort(files)
	g := &identicalGroups{files: slices.Compact(files)}
	g.places = make([]int32, len(g.files))
	for place := range g.places {
		g.places[place] = int32(place)
	}
	for _, link := range links {
		one, _ := slices.BinarySearch(g.files, link[0])
		other, _ := slices.BinarySearch(g.files, link[1])
		low, high := g.lowest(int32(one)), g.lowest(int32(other))
		g.places[max(low, high)] = min(low, high)
	}
	return g
}

// lowest returns the place of the lowest File in the group of the File at place.
func (g *identicalGroups) lowest(place int32) int32 {
	for g.places[place] != place {
		// Every step moves the File closer to the lowest one, which keeps long chains short.
		g.places[place] = g.places[g.places[place]]
		place = g.places[place]
	}
	return place
}

// inScope restricts originals to the selected Locations, without what lies in their Trash. Library takes them all.
func (scope IdenticalScope) inScope(originals *gorm.DB) *gorm.DB {
	if scope.Source == IdenticalLibrary {
		return originals
	}
	roots := make([]int64, 0, len(scope.Roots))
	for _, root := range scope.Roots {
		roots = append(roots, root.LocationID)
	}
	return originals.Where("location_id IN ?", roots).
		Where("path <> ? AND NOT (path >= ? AND path < ?)", LocationTrashDirectory, LocationTrashDirectory+"/", LocationTrashDirectory+"0")
}

// includes is inScope for an original that was read by its File.
func (scope IdenticalScope) includes(original *FileLocation) bool {
	return scope.Source == IdenticalLibrary || !IsLocationTrashPath(original.Path) &&
		slices.ContainsFunc(scope.Roots, func(root IdenticalRoot) bool { return root.LocationID == original.LocationID })
}

// groupIdentical reads every recorded signature of the scope once, in signature order, so equal content stands
// side by side, and joins the Files that hold it. In memory it keeps only the IDs of Files that share content and of
// those in the Trash. The order is that of an expression, which the database sorts: in the order of the signature
// index it would look up every row on its own, all over the table.
func groupIdentical(tx *gorm.DB, scope IdenticalScope) (*identicalGroups, error) {
	signatures := scope.inScope(tx.Model(&FileLocation{})).Select("signature, file_id").
		Where("is_dir = ? AND signature IS NOT NULL", false).Order("COALESCE(signature, signature), file_id")
	trashed := make(map[int64]struct{})
	if scope.Source == IdenticalLibrary {
		// A File in the Trash connects no others, so it is left out before grouping.
		var ids []int64
		if err := tx.Raw(`WITH RECURSIVE trash(id) AS (
			SELECT id FROM files WHERE parent_id = ? UNION ALL SELECT files.id FROM files JOIN trash ON files.parent_id = trash.id
		) SELECT id FROM trash`, TrashFileID).Scan(&ids).Error; err != nil {
			return nil, fmt.Errorf("list the Files in the Trash failed, %w", err)
		}
		for _, id := range ids {
			trashed[id] = struct{}{}
		}

		// Saved versions are content of their File beside its original.
		signatures = tx.Raw(`SELECT signature, file_id FROM (
			SELECT signature, file_id FROM file_locations WHERE is_dir = ? AND signature IS NOT NULL
			UNION ALL SELECT signature, file_id FROM file_versions
		) AS content ORDER BY COALESCE(signature, signature), file_id`, false)
	}
	rows, err := signatures.Rows()
	if err != nil {
		return nil, fmt.Errorf("read recorded signatures failed, %w", err)
	}
	defer rows.Close()

	var links [][2]int64
	var last []byte
	var first, previous int64
	for rows.Next() {
		var signature sql.RawBytes
		var fileID int64
		if err := rows.Scan(&signature, &fileID); err != nil {
			return nil, fmt.Errorf("read recorded signature failed, %w", err)
		}
		if _, found := trashed[fileID]; found || len(signature) == 0 {
			continue
		}
		if !bytes.Equal(signature, last) {
			last, first, previous = append(last[:0], signature...), fileID, fileID
			continue
		}
		// The original of a File and its saved version stand side by side.
		if fileID != previous {
			links, previous = append(links, [2]int64{first, fileID}), fileID
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read recorded signatures failed, %w", err)
	}
	return newIdenticalGroups(links), nil
}

// collect groups the Files of the scope and stages the members of the groups, with what the retained result shows
// and its fingerprints cover.
func (s *IdenticalSnapshot) collect(ctx context.Context, l *Library, scope IdenticalScope) error {
	tx := l.readDB().WithContext(ctx)
	groups, err := groupIdentical(tx, scope)
	if err != nil {
		return err
	}
	for start := 0; start < len(groups.files); start += identicalBatch {
		ids := groups.files[start:min(start+identicalBatch, len(groups.files))]
		nodes := make(map[int64]*identicalNode, len(ids))
		for index, id := range ids {
			nodes[id] = &identicalNode{FileID: id, Component: groups.files[groups.lowest(int32(start+index))]}
		}

		// The recorded original belongs to the fingerprint also when it has no signature.
		var originals []*FileLocation
		if err := tx.Where("file_id IN ?", ids).Find(&originals).Error; err != nil {
			return fmt.Errorf("read identical originals failed, %w", err)
		}
		edges := make([]identicalEdge, 0, len(ids))
		for _, original := range originals {
			if !scope.includes(original) {
				continue
			}
			node := nodes[original.FileID]
			node.Original, node.Size, node.Name, node.Path = original, &original.Size, filepath.Base(original.Path), original.Path
			if len(original.Signature) > 0 {
				edges = append(edges, identicalEdge{FileID: original.FileID, Signature: original.Signature})
			}
		}
		if scope.Source == IdenticalLibrary {
			saved, err := l.describeIdenticalFiles(ctx, ids, nodes)
			if err != nil {
				return err
			}
			edges = append(edges, saved...)
		} else {
			maps.DeleteFunc(nodes, func(_ int64, node *identicalNode) bool { return node.Original == nil })
		}

		// A File or an original that left the scope since the signatures were read is in no group any more.
		staged := slices.SortedFunc(maps.Values(nodes), func(a, b *identicalNode) int { return cmp.Compare(a.FileID, b.FileID) })
		edges = slices.DeleteFunc(edges, func(edge identicalEdge) bool { return nodes[edge.FileID] == nil })
		if len(staged) == 0 {
			continue
		}
		if err := s.db.Create(&staged).Error; err != nil {
			return fmt.Errorf("stage identical Files failed, %w", err)
		}
		if err := s.db.CreateInBatches(&edges, identicalBatch).Error; err != nil {
			return fmt.Errorf("stage identical content failed, %w", err)
		}
	}
	return nil
}

// describeIdenticalFiles gives nodes their Library names and paths, and those without an original the size of
// their latest saved version. It removes the nodes without a File and returns the saved content of all.
func (l *Library) describeIdenticalFiles(ctx context.Context, ids []int64, nodes map[int64]*identicalNode) ([]identicalEdge, error) {
	files, err := l.ReadFileRows(ctx, ids)
	if err != nil {
		return nil, err
	}
	paths, err := l.ReadFilePaths(ctx, slices.Collect(maps.Values(files)))
	if err != nil {
		return nil, err
	}
	var unlinked []int64
	for _, id := range ids {
		node, file := nodes[id], files[id]
		if file == nil {
			delete(nodes, id)
			continue
		}
		node.Name, node.Path = file.Name, strings.TrimPrefix(paths[id], "/")
		if node.Original == nil {
			unlinked = append(unlinked, id)
		}
	}

	tx := l.readDB().WithContext(ctx)
	latest, err := latestVersions(tx, unlinked)
	if err != nil {
		return nil, err
	}
	for id, version := range latest {
		nodes[id].Size = &version.Size
	}
	var versions []FileVersion
	if err := tx.Select("id, file_id, signature").Where("file_id IN ?", ids).Find(&versions).Error; err != nil {
		return nil, fmt.Errorf("read identical saved versions failed, %w", err)
	}
	edges := make([]identicalEdge, 0, len(versions))
	for _, version := range versions {
		edges = append(edges, identicalEdge{FileID: version.FileID, VersionID: version.ID, Signature: version.Signature})
	}
	return edges, nil
}
