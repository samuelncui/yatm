package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/treeops"
	"gorm.io/gorm"
)

// FileTree exposes logical storage primitives to the shared organization engine. Planning reads use
// the reader pool; each primitive commits on its own through the Library's writer.
func (l *Library) FileTree() treeops.Store { return &fileTree{lib: l, db: l.readDB()} }

// moveTree keeps direct Library callers on the same organization engine as Files.
func (l *Library) moveTree(ctx context.Context, file *File, name string) error {
	// Validate the selected identity before allocating the bounded temporary plan.
	if file == nil || file.ID <= 0 {
		return fmt.Errorf("move requires a stored File")
	}
	if _, err := l.GetFile(ctx, file.ID); err != nil {
		return err
	}
	resultID, err := l.organizeTree(ctx, treeops.Request{Kind: treeops.Move, Sources: []string{strconv.FormatInt(file.ID, 10)}, Destination: strconv.FormatInt(file.ParentID, 10), Name: name})
	if err != nil {
		return err
	}
	stored, err := l.GetFile(ctx, resultID)
	if err != nil {
		return err
	}
	*file = *stored
	return nil
}

// organizeTree freezes the plan before any change and runs shared tree rules.
func (l *Library) organizeTree(ctx context.Context, request treeops.Request) (resultID int64, returnErr error) {
	// The request owns its temporary plan until execution and result delivery finish.
	temporary, err := resource.OpenTemporaryDB(l.work, "yatm-logical-operation-")
	if err != nil {
		return 0, err
	}
	defer func() { returnErr = errors.Join(returnErr, temporary.Close()) }()

	// Keep the plan schema with the existing organization engine.
	engine, err := treeops.New(ctx, temporary.DB, l.FileTree(), treeops.Options{})
	if err != nil {
		return 0, err
	}
	if err := engine.Prepare(ctx, request); err != nil {
		return 0, err
	}

	// The surviving identity is the File of the last settled primitive.
	if err := engine.Run(ctx, func(result treeops.Result) error {
		if result.Outcome != treeops.Succeeded {
			return fmt.Errorf("logical operation failed: %s", result.Error)
		}
		if result.FileID != 0 {
			resultID = result.FileID
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return resultID, nil
}

type fileTree struct {
	lib *Library
	db  *gorm.DB
}

func (s *fileTree) Stat(ctx context.Context, ref string) (treeops.Node, error) {
	// Pending paths resolve only within the logical root, never against a physical namespace.
	if strings.HasPrefix(ref, "path:") {
		value := strings.TrimPrefix(ref, "path:")
		parent := treeops.Node{Ref: "0", Exists: true, Directory: true}
		for _, name := range strings.Split(value, "/") {
			next, err := s.ResolveChild(ctx, parent, name, true)
			if err != nil {
				return treeops.Node{}, err
			}
			parent = next
		}
		return parent, nil
	}
	if ref == "0" {
		return treeops.Node{Ref: "0", Exists: true, Directory: true}, nil
	}
	id, err := strconv.ParseInt(ref, 10, 64)
	if err != nil {
		return treeops.Node{}, fmt.Errorf("invalid logical reference, %w", err)
	}
	var row fileRow
	err = s.db.WithContext(ctx).First(&row, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return treeops.Node{Ref: ref}, nil
	}
	if err != nil {
		return treeops.Node{}, err
	}

	// Derive display paths using bounded ancestry; the stable reference remains the File ID.
	parents, err := listFileRowParents(s.db.WithContext(ctx), row.ParentID)
	if err != nil {
		return treeops.Node{}, err
	}
	names := make([]string, 0, len(parents)+1)
	inTrash := false
	for _, parent := range parents {
		names = append(names, parent.Name)
		inTrash = inTrash || parent.ID == TrashFileID
	}
	names = append(names, row.Name)
	node := logicalNode(row.file(), strings.Join(names, "/"))
	if inTrash {
		node.Deletion = treeops.Purge
	}
	return node, nil
}

func logicalNode(file *File, display string) treeops.Node {
	return treeops.Node{Ref: strconv.FormatInt(file.ID, 10), Parent: strconv.FormatInt(file.ParentID, 10), Name: file.Name,
		Path: display, Exists: true, Directory: file.Kind == entity.FileKind_FILE_KIND_DIRECTORY, FileID: file.ID,
		Protected: file.ID <= 0, Deletion: treeops.Detach}
}

func (s *fileTree) WalkChildren(ctx context.Context, parent treeops.Node, visit func(treeops.Node) error) error {
	// Logical traversal visits stable File-ID pages and keeps only the IDs of the directory.
	if !parent.Exists || !parent.Directory {
		return fmt.Errorf("source is not a directory")
	}
	parentID, err := strconv.ParseInt(parent.Ref, 10, 64)
	if err != nil {
		return err
	}
	// The children are listed once: the parent index holds them in name order, so a query paging by ID would
	// sort every remaining child again for each page.
	db := s.db.WithContext(ctx)
	var ids []int64
	if err := db.Model(&fileRow{}).Where("parent_id = ?", parentID).Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	for page := range slices.Chunk(ids, treeops.PageSize) {
		var rows []*fileRow
		if err := db.Where("id IN ?", page).Order("id").Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}

			// An entry that left the directory since the listing is no longer its child.
			if row.ParentID != parentID {
				continue
			}
			child := logicalNode(row.file(), displayChild(parent.Path, row.Name))
			if parent.FileID == TrashFileID || parent.Deletion == treeops.Purge {
				child.Deletion = treeops.Purge
			}
			if err := visit(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func displayChild(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

func (s *fileTree) ResolveChild(ctx context.Context, parent treeops.Node, name string, _ bool) (treeops.Node, error) {
	// Only ordinary names reach this boundary; relative shortcuts are resolved by the engine.
	if err := entity.ValidatePathComponent(name); err != nil {
		return treeops.Node{}, fmt.Errorf("invalid logical child name, %w", err)
	}

	// Trash accepts no new entries, whatever name path a Move or Mkdir spells out.
	if parent.FileID == TrashFileID || parent.Deletion == treeops.Purge {
		return treeops.Node{}, fmt.Errorf("Trash cannot be an operation destination")
	}

	// Missing ancestors defer lookup until the shared plan creates them.
	childPath := displayChild(parent.Path, name)
	absent := treeops.Node{Ref: "path:" + childPath, Parent: parent.Ref, Name: name, Path: childPath}
	if !parent.Exists {
		return absent, nil
	}

	// Match an existing child by its exact name under the stored parent identity.
	id, err := strconv.ParseInt(parent.Ref, 10, 64)
	if err != nil {
		return treeops.Node{}, err
	}
	var row fileRow
	err = s.db.WithContext(ctx).Where("parent_id = ? AND name = ?", id, name).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return absent, nil
	}
	if err != nil {
		return treeops.Node{}, err
	}
	return logicalNode(row.file(), childPath), nil
}

// CheckTree refuses a directory taking the root name of Trash, which would merge it into the Trash,
// and moving a directory deeper when a descendant would then exceed the File ancestry bound; a
// directory moved no deeper keeps its subtree within the bound it met. Display paths name every
// ancestor, so their separators count the ancestors.
func (s *fileTree) CheckTree(ctx context.Context, source, target treeops.Node) error {
	if target.Parent == "0" && target.Name == TrashName {
		return errReservedTrashName
	}

	ancestors := strings.Count(target.Path, "/")
	if ancestors <= strings.Count(source.Path, "/") {
		return nil
	}
	return checkSubtreeDepth(ctx, s.db, source.FileID, ancestors)
}

func (s *fileTree) ApplyPrimitive(ctx context.Context, p treeops.Primitive) (treeops.Receipt, error) {
	source := p.Source
	if p.Kind == treeops.Delete {
		return s.detach(ctx, source)
	}
	if p.Kind == treeops.RemoveEmpty {
		return s.removeEmpty(ctx, source, p.Target)
	}
	if p.Kind == treeops.Merge {
		return s.merge(ctx, source, p.Target)
	}

	parentID, err := s.parentID(ctx, p.Target)
	if err != nil {
		return treeops.Receipt{}, err
	}

	// The directory is checked and the row written below it in one transaction, so no merge or removal takes
	// the directory away in between. The unique parent/name index refuses a name that is taken.
	var file File
	if err := resource.WriteTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		if err := validateFileParent(tx, parentID, source.FileID); err != nil {
			return err
		}
		switch p.Kind {
		case treeops.Mkdir:
			file = File{ParentID: parentID, Name: p.Target.Name, Kind: entity.FileKind_FILE_KIND_DIRECTORY}
			return createFileRow(tx, &file)
		case treeops.Move:
			var row fileRow
			if err := tx.First(&row, source.FileID).Error; err != nil {
				return err
			}
			file = *row.file()
			file.ParentID, file.Name = parentID, p.Target.Name
			return saveFileRow(tx, &file)
		default:
			return fmt.Errorf("unsupported logical primitive")
		}
	}); err != nil {
		return treeops.Receipt{}, err
	}
	return treeops.Receipt{Node: logicalNode(&file, p.Target.Path), Changed: true}, nil
}

// parentID resolves the directory of a planned target; a planned parent was created by an earlier
// primitive of this root, so it is resolved by path.
func (s *fileTree) parentID(ctx context.Context, target treeops.Node) (int64, error) {
	ref := target.Parent
	if strings.HasPrefix(ref, "path:") {
		parent, err := s.Stat(ctx, ref)
		if err != nil {
			return 0, err
		}
		ref = parent.Ref
	}
	id, err := strconv.ParseInt(ref, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("target parent is missing: %q", target.Path)
	}
	return id, nil
}

// checkSubtreeDepth refuses giving directory id that many ancestors when a descendant would then
// exceed the File ancestry bound. One recursive query reads the subtree's height, never deeper
// than the bound allows.
func checkSubtreeDepth(ctx context.Context, tx *gorm.DB, id int64, ancestors int) error {
	limit := maxFilePathDepth - ancestors
	var height int
	if err := tx.WithContext(ctx).Raw(`WITH RECURSIVE tree(id, depth) AS (
	SELECT id, 1 FROM files WHERE parent_id = ?
	UNION ALL SELECT files.id, tree.depth + 1 FROM files JOIN tree ON files.parent_id = tree.id WHERE tree.depth <= ?
) SELECT COALESCE(MAX(depth), 0) FROM tree`, id, limit).Scan(&height).Error; err != nil {
		return fmt.Errorf("read moved directory depth failed, %w", err)
	}
	if height > limit {
		return fmt.Errorf("File ancestry would exceed %d levels", maxFilePathDepth)
	}
	return nil
}

func (s *fileTree) removeEmpty(ctx context.Context, source, target treeops.Node) (treeops.Receipt, error) {
	// Merge metadata only after the shared engine moved all children into the surviving directory.
	// Merging the source's tags and Note into the target and removing the source is one fact: a
	// repeat after only the merge would append the Note again.
	err := resource.ExclusiveTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		// A Job can add a child after the plan, such as a Scan publishing into Unforged; removing
		// the source would orphan it, so the directory stays and a repeat merges the newcomer.
		var child []int64
		if err := tx.Model(ModelFile).Where("parent_id = ?", source.FileID).Limit(1).Pluck("id", &child).Error; err != nil {
			return err
		}
		if len(child) != 0 {
			return fmt.Errorf("source directory is not empty")
		}
		var fromRow, toRow fileRow
		if err := tx.First(&fromRow, source.FileID).Error; err != nil {
			return err
		}
		if err := tx.First(&toRow, target.FileID).Error; err != nil {
			return err
		}
		from, to := fromRow.file(), toRow.file()
		if err := s.lib.mergeFileMetadata(ctx, tx, from, to); err != nil {
			return err
		}
		if err := saveFileRow(tx, to); err != nil {
			return err
		}
		return deleteFileRows(ctx, tx, []int64{from.ID})
	})
	if err != nil {
		return treeops.Receipt{}, err
	}
	return treeops.Receipt{Node: target, Changed: true}, nil
}

// Mergeable allows a File to merge into another unless both have an original.
func (s *fileTree) Mergeable(ctx context.Context, source, target treeops.Node) (bool, error) {
	_, err := mergeOriginal(s.db.WithContext(ctx), source.FileID, target.FileID)
	if errors.Is(err, errBothOriginals) {
		return false, nil
	}
	return err == nil, err
}

// merge folds a File into the File holding its target path, which is the result. Its versions join
// the target by signature, its tags and Note join the target's, its original moves there with its
// tracking keys when only it has one, and its row is then deleted rather than sent to Trash, since
// everything it held now belongs to the target. These rows form one fact: a failure leaves both
// Files unchanged.
func (s *fileTree) merge(ctx context.Context, source, target treeops.Node) (treeops.Receipt, error) {
	err := resource.ExclusiveTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		// Planning applied the same original rule; an original gained since then fails the merge.
		original, err := mergeOriginal(tx, source.FileID, target.FileID)
		if err != nil {
			return err
		}
		var fromRow, toRow fileRow
		if err := tx.First(&fromRow, source.FileID).Error; err != nil {
			return err
		}
		if err := tx.First(&toRow, target.FileID).Error; err != nil {
			return err
		}

		// The target takes over the source's annotations, history and original before the source goes.
		from, to := fromRow.file(), toRow.file()
		if err := s.lib.mergeFileMetadata(ctx, tx, from, to); err != nil {
			return err
		}
		if err := saveFileRow(tx, to); err != nil {
			return err
		}
		if err := mergeVersions(tx, from.ID, to.ID); err != nil {
			return err
		}
		if original != nil {
			if err := moveOriginal(tx, original, to.ID); err != nil {
				return err
			}
		}
		return deleteFileRows(ctx, tx, []int64{from.ID})
	})
	if err != nil {
		return treeops.Receipt{}, err
	}
	return treeops.Receipt{Node: target, Changed: true}, nil
}

// Purge permanently removes entries inside Trash with their saved versions and save observations,
// tags, Notes and original associations. One transaction commits the batch, so each entry goes with
// its dependent rows; the engine passes descendants before their directories, and a batch with a directory
// that got another File since it was listed is refused, so no File is left without its parent. Media
// inventory, Preview and the original files on disk are not touched.
func (s *fileTree) Purge(ctx context.Context, nodes []treeops.Node) error {
	ids := make([]int64, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.FileID)
	}
	return resource.ExclusiveTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		if err := deleteFileRows(ctx, tx, ids); err != nil {
			return err
		}
		for batch := range slices.Chunk(ids, batchSize) {
			var added []string
			if err := tx.Model(ModelFile).Where("parent_id IN ?", batch).Limit(1).Pluck("name", &added).Error; err != nil {
				return err
			}
			if len(added) != 0 {
				return fmt.Errorf("directory is not empty, %q was added meanwhile", added[0])
			}
		}
		return nil
	})
}

// CountPermanentRemoval counts what a permanent Remove of the given entries deletes, with one
// read-only recursive query: the Files and directories of their subtrees and those entries' saved
// versions.
func (l *Library) CountPermanentRemoval(ctx context.Context, ids []int64) (files, directories, versions int64, err error) {
	var counts struct{ Files, Directories, Versions int64 }
	directory := entity.FileKind_FILE_KIND_DIRECTORY
	if err := l.readDB().WithContext(ctx).Raw(`WITH RECURSIVE tree(id, kind) AS (
	SELECT id, kind FROM files WHERE id IN ?
	UNION SELECT files.id, files.kind FROM files JOIN tree ON files.parent_id = tree.id
) SELECT COUNT(CASE WHEN kind <> ? THEN 1 END) AS files, COUNT(CASE WHEN kind = ? THEN 1 END) AS directories,
	COALESCE(SUM(versions), 0) AS versions
FROM (SELECT tree.kind, (SELECT COUNT(*) FROM file_versions WHERE file_versions.file_id = tree.id) AS versions FROM tree) counted`,
		ids, directory, directory).Scan(&counts).Error; err != nil {
		return 0, 0, 0, fmt.Errorf("count permanent removal failed, %w", err)
	}
	return counts.Files, counts.Directories, counts.Versions, nil
}

func (s *fileTree) detach(ctx context.Context, source treeops.Node) (treeops.Receipt, error) {
	// Trash is a logical detach, not recursive deletion of bytes or saved file identities.
	if source.FileID <= 0 {
		return treeops.Receipt{}, fmt.Errorf("Library root is protected")
	}
	// The Trash container's name is checked, then inserted, together with the move into it.
	err := resource.WriteTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		trash, err := s.lib.newTrash(ctx, tx)
		if err != nil {
			return err
		}
		var row fileRow
		if err := tx.First(&row, source.FileID).Error; err != nil {
			return err
		}
		return placeInTrash(ctx, tx, trash.ID, []*File{row.file()})
	})
	if err != nil {
		return treeops.Receipt{}, err
	}
	return treeops.Receipt{Node: source, Changed: true}, nil
}

// placeInTrash retains names and identities under independently allocated File-ID containers.
// The caller owns the checkpoint, transaction and any history/original retirement policy.
func placeInTrash(ctx context.Context, tx *gorm.DB, checkpointID int64, files []*File) error {
	// Bound name lookup and directory creation even when a Merge visitor supplies a larger page.
	for batch := range slices.Chunk(files, batchSize) {
		names := make([]string, 0, len(batch))
		for _, file := range batch {
			if file == nil || file.ID <= 0 {
				return fmt.Errorf("Trash placement requires stored Files")
			}
			names = append(names, strconv.FormatInt(file.ID, 10))
		}
		var occupied []string
		if err := tx.WithContext(ctx).Model(&fileRow{}).Where("parent_id = ? AND name IN ?", checkpointID, names).
			Pluck("name", &occupied).Error; err != nil {
			return err
		}
		used := make(map[string]bool, len(occupied))
		for _, name := range occupied {
			used[name] = true
		}

		// Existing user organization is never reused or overwritten, including an old empty container.
		folders := make([]fileRow, 0, len(batch))
		for _, name := range names {
			candidate, err := entity.ResolveName(name, func(candidate string) (bool, error) {
				if candidate == name {
					return used[name], nil
				}
				stored, err := storedChild(tx.WithContext(ctx), checkpointID, candidate)
				return stored != nil, err
			})
			if err != nil {
				return err
			}
			folders = append(folders, fileRow{ParentID: checkpointID, Name: candidate, Kind: entity.FileKind_FILE_KIND_DIRECTORY})
		}
		if err := tx.WithContext(ctx).Create(&folders).Error; err != nil {
			return err
		}

		// Only the parent changes; physical originals, saved history and annotations belong to callers.
		for index, file := range batch {
			if err := tx.WithContext(ctx).Model(&fileRow{}).Where("id = ?", file.ID).Update("parent_id", folders[index].ID).Error; err != nil {
				return err
			}
			file.ParentID = folders[index].ID
		}
	}
	return nil
}
