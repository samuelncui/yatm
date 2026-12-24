package library

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/treeops"
	"gorm.io/gorm"
)

// SavedContents identifies each File's content by the signature of its latest saved version, which
// is what a copy of it takes. Directories and Files without a saved version are absent.
func (s *fileTree) SavedContents(ctx context.Context, nodes []treeops.Node) (map[string][]byte, error) {
	refs := make(map[int64]string, len(nodes))
	ids := make([]int64, 0, len(nodes))
	for _, node := range nodes {
		if node.Directory {
			continue
		}
		refs[node.FileID] = node.Ref
		ids = append(ids, node.FileID)
	}

	contents := make(map[string][]byte, len(ids))
	for batch := range slices.Chunk(ids, batchSize) {
		versions, err := latestVersions(s.db.WithContext(ctx), batch)
		if err != nil {
			return nil, err
		}
		for _, version := range versions {
			contents[refs[version.FileID]] = version.Signature
		}
	}
	return contents, nil
}

// Copy creates the targets of a batch of Copy primitives in one transaction, so that no File exists
// without its saved version. A new File takes its source's name as planned, Note, tags and latest
// saved version with that version's save dates, and has no original: nothing on disks or Media is
// read or written. A directory that already exists takes the source's tags and Note.
func (s *fileTree) Copy(ctx context.Context, primitives []treeops.Primitive) ([]treeops.Receipt, error) {
	var receipts []treeops.Receipt
	err := resource.WriteTransaction(s.lib.db.WithContext(ctx), func(tx *gorm.DB) error {
		batch := &fileCopyBatch{lib: s.lib, tx: tx, receipts: make([]treeops.Receipt, len(primitives)), parents: map[string]int64{}}
		if err := batch.readSources(ctx, primitives); err != nil {
			return err
		}

		// Directories are created as they come, since later primitives resolve them by path; the
		// Files, which hold nothing, are then inserted together.
		var files []int
		for index, primitive := range primitives {
			if !primitive.Source.Directory {
				files = append(files, index)
				continue
			}
			if err := batch.copyDirectory(ctx, index, primitive); err != nil {
				return err
			}
		}
		if err := batch.copyFiles(ctx, primitives, files); err != nil {
			return err
		}
		receipts = batch.receipts
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipts, nil
}

// fileCopyBatch is the state of one Copy transaction.
type fileCopyBatch struct {
	lib      *Library
	tx       *gorm.DB
	sources  map[int64]*File
	tags     map[int64][]string
	receipts []treeops.Receipt
	// parents caches the validated directory of each target parent reference.
	parents map[string]int64
}

func (b *fileCopyBatch) readSources(ctx context.Context, primitives []treeops.Primitive) error {
	ids := make([]int64, 0, len(primitives))
	for _, primitive := range primitives {
		ids = append(ids, primitive.Source.FileID)
	}

	b.sources = make(map[int64]*File, len(ids))
	for batch := range slices.Chunk(ids, batchSize) {
		rows, err := readFileRows(b.tx, batch...)
		if err != nil {
			return err
		}
		for id, file := range rows {
			b.sources[id] = file
		}
	}

	tags, err := b.lib.mGetFileTags(ctx, b.tx, ids...)
	if err != nil {
		return err
	}
	b.tags = tags
	return nil
}

func (b *fileCopyBatch) source(primitive treeops.Primitive) (*File, error) {
	source := b.sources[primitive.Source.FileID]
	if source == nil {
		return nil, fmt.Errorf("%w, path=%q", ErrFileNotFound, primitive.Source.Path)
	}
	return source, nil
}

func (b *fileCopyBatch) parent(ctx context.Context, target treeops.Node) (int64, error) {
	if id, found := b.parents[target.Parent]; found {
		return id, nil
	}

	id, err := (&fileTree{lib: b.lib, db: b.tx}).parentID(ctx, target)
	if err != nil {
		return 0, err
	}
	if err := validateFileParent(b.tx, id, 0); err != nil {
		return 0, err
	}
	b.parents[target.Parent] = id
	return id, nil
}

func (b *fileCopyBatch) copyDirectory(ctx context.Context, index int, primitive treeops.Primitive) error {
	source, err := b.source(primitive)
	if err != nil {
		return err
	}
	parentID, err := b.parent(ctx, primitive.Target)
	if err != nil {
		return err
	}
	stored, err := storedChild(b.tx, parentID, primitive.Target.Name)
	if err != nil {
		return err
	}

	// A new directory takes the annotations as they are.
	if stored == nil {
		file := &File{ParentID: parentID, Name: primitive.Target.Name, Kind: entity.FileKind_FILE_KIND_DIRECTORY, Note: source.Note}
		if err := createFileRow(b.tx, file); err != nil {
			return fmt.Errorf("create copied directory failed, %w", err)
		}
		if err := insertFileTags(ctx, b.tx, []int64{file.ID}, b.tags[source.ID]); err != nil {
			return err
		}
		b.receipts[index] = treeops.Receipt{Node: logicalNode(file, primitive.Target.Path), Changed: true}
		return nil
	}
	if stored.Kind != entity.FileKind_FILE_KIND_DIRECTORY {
		return fmt.Errorf("%w, path=%q", ErrNotDirectory, primitive.Target.Path)
	}

	// An existing directory unions them as a merge does, except that a Note it already holds, such as
	// one an interrupted copy added, is not appended again.
	target, note := stored.file(), source.Note
	if strings.Contains("\n\n"+target.Note+"\n\n", "\n\n"+note+"\n\n") {
		note = ""
	}
	before := target.Note
	if err := b.lib.mergeFileMetadata(ctx, b.tx, &File{ID: source.ID, Note: note}, target); err != nil {
		return err
	}
	if target.Note != before {
		if err := saveFileRow(b.tx, target); err != nil {
			return err
		}
	}
	b.receipts[index] = treeops.Receipt{Node: logicalNode(target, primitive.Target.Path), Changed: true}
	return nil
}

// copyFiles creates the Files at the primitives named by indexes, each table's rows in bulk.
func (b *fileCopyBatch) copyFiles(ctx context.Context, primitives []treeops.Primitive, indexes []int) error {
	if len(indexes) == 0 {
		return nil
	}

	rows := make([]*fileRow, 0, len(indexes))
	sourceIDs := make([]int64, 0, len(indexes))
	for _, index := range indexes {
		primitive := primitives[index]
		source, err := b.source(primitive)
		if err != nil {
			return err
		}
		parentID, err := b.parent(ctx, primitive.Target)
		if err != nil {
			return err
		}
		rows = append(rows, &fileRow{ParentID: parentID, Name: primitive.Target.Name, Kind: entity.FileKind_FILE_KIND_REGULAR, Note: source.Note})
		sourceIDs = append(sourceIDs, source.ID)
	}
	saved, dates, err := b.readSaved(sourceIDs)
	if err != nil {
		return err
	}
	if err := b.tx.CreateInBatches(rows, batchSize).Error; err != nil {
		return fmt.Errorf("create copied Files failed, %w", err)
	}

	// The unique parent/name index has placed every File; its tags and saved version follow.
	var tags []*FileTag
	versions := make([]*FileVersion, 0, len(rows))
	for position, row := range rows {
		sourceID := sourceIDs[position]
		version := saved[sourceID]
		if version == nil {
			return fmt.Errorf("source has no saved version, path=%q", primitives[indexes[position]].Source.Path)
		}
		versions = append(versions, &FileVersion{FileID: row.ID, Signature: version.Signature,
			Size: version.Size, Mode: version.Mode, MtimeNS: version.MtimeNS})
		for _, tag := range b.tags[sourceID] {
			tags = append(tags, &FileTag{FileID: row.ID, Tag: tag})
		}
		b.receipts[indexes[position]] = treeops.Receipt{Node: logicalNode(row.file(), primitives[indexes[position]].Target.Path), Changed: true}
	}
	if len(tags) != 0 {
		if err := b.tx.CreateInBatches(tags, batchSize).Error; err != nil {
			return fmt.Errorf("copy File tags failed, %w", err)
		}
	}
	if err := b.tx.CreateInBatches(versions, batchSize).Error; err != nil {
		return fmt.Errorf("copy saved versions failed, %w", err)
	}

	var archives []*FileVersionArchive
	for position, version := range versions {
		for _, date := range dates[saved[sourceIDs[position]].ID] {
			archives = append(archives, &FileVersionArchive{VersionID: version.ID, ArchivedAtNS: date})
		}
	}
	if len(archives) == 0 {
		return nil
	}
	if err := b.tx.CreateInBatches(archives, batchSize).Error; err != nil {
		return fmt.Errorf("copy archive dates failed, %w", err)
	}
	return nil
}

// readSaved reads each source's latest saved version, by File ID, and the save dates of those
// versions, by version ID.
func (b *fileCopyBatch) readSaved(fileIDs []int64) (map[int64]*FileVersion, map[int64][]int64, error) {
	saved := make(map[int64]*FileVersion, len(fileIDs))
	dates := make(map[int64][]int64, len(fileIDs))
	for batch := range slices.Chunk(fileIDs, batchSize) {
		versions, err := latestVersions(b.tx, batch)
		if err != nil {
			return nil, nil, err
		}
		ids := make([]int64, 0, len(versions))
		for _, version := range versions {
			saved[version.FileID] = version
			ids = append(ids, version.ID)
		}

		var observations []*FileVersionArchive
		if err := b.tx.Where("version_id IN ?", ids).Order("version_id, archived_at_ns").Find(&observations).Error; err != nil {
			return nil, nil, fmt.Errorf("read archive dates failed, %w", err)
		}
		for _, observation := range observations {
			dates[observation.VersionID] = append(dates[observation.VersionID], observation.ArchivedAtNS)
		}
	}
	return saved, dates, nil
}
