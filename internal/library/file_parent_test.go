package library

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// requireFileParents checks that every File stands in a directory of the Library.
func requireFileParents(t *testing.T, db *gorm.DB) {
	t.Helper()
	var orphans []string
	require.NoError(t, db.Raw("SELECT name FROM files WHERE parent_id <> 0 AND "+
		"NOT EXISTS (SELECT 1 FROM files parents WHERE parents.id = files.parent_id AND parents.kind = ?)", entity.FileKind_FILE_KIND_DIRECTORY).
		Scan(&orphans).Error)
	require.Empty(t, orphans, "Files without their directory")
}

func TestADirectoryIsNotMergedAwayWhileAFileIsWrittenBelowIt(t *testing.T) {
	// The check of the directory and the write below it are one step for a merge that removes the directory
	// when it is empty: the merge runs before both and the write fails, or after both and the merge refuses.
	ctx := context.Background()
	for name, write := range map[string]func(*Library, *File, *File) error{
		"Mkdir": func(lib *Library, directory, _ *File) error {
			parent := logicalNode(directory, "from")
			_, err := lib.FileTree().ApplyPrimitive(ctx, treeops.Primitive{Kind: treeops.Mkdir,
				Target: treeops.Node{Parent: parent.Ref, Name: "child", Path: "from/child"}})
			return err
		},
		"Move": func(lib *Library, directory, file *File) error {
			_, err := lib.FileTree().ApplyPrimitive(ctx, treeops.Primitive{Kind: treeops.Move, Source: logicalNode(file, "file"),
				Target: treeops.Node{Parent: logicalNode(directory, "from").Ref, Name: "child", Path: "from/child"}})
			return err
		},
		"MkdirAll": func(lib *Library, directory, _ *File) error {
			_, err := lib.MkdirAll(ctx, directory.ID, "child", 0o755)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, lib := newTestLibrary(t)
			from, err := lib.MkdirAll(ctx, Root.ID, "from", 0o755)
			require.NoError(t, err)
			into, err := lib.MkdirAll(ctx, Root.ID, "into", 0o755)
			require.NoError(t, err)
			file := &File{Name: "file", Kind: entity.FileKind_FILE_KIND_REGULAR}
			require.NoError(t, lib.SaveFile(ctx, file))

			// The merge starts once the directory was checked and before the row below it is written.
			merged := make(chan error, 1)
			var once sync.Once
			start := func(tx *gorm.DB) {
				if row, ok := tx.Statement.Dest.(*fileRow); !ok || row.Name != "child" {
					return
				}
				once.Do(func() {
					done := make(chan struct{})
					go func() {
						defer close(done)
						_, err := lib.FileTree().ApplyPrimitive(ctx, treeops.Primitive{Kind: treeops.RemoveEmpty,
							Source: logicalNode(from, "from"), Target: logicalNode(into, "into")})
						merged <- err
					}()
					select {
					case <-done:
					case <-time.After(200 * time.Millisecond):
					}
				})
			}
			require.NoError(t, lib.db.Callback().Create().Before("gorm:begin_transaction").Register("test:merge", start))
			require.NoError(t, lib.db.Callback().Update().Before("gorm:begin_transaction").Register("test:merge", start))
			_ = write(lib, from, file)
			require.ErrorContains(t, <-merged, "not empty")
			requireFileParents(t, db)
		})
	}
}

func TestAnAdmissionFindsItsDirectoriesAgainInEachBatch(t *testing.T) {
	// Between two batches of one Media, the user merges the directory that the first batch created into
	// another one. The second batch creates it again.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	media := &Media{ID: 1, Identity: "ABC001"}
	admission := &archiveAdmission{db: lib.db.WithContext(ctx), result: new(ArchiveImportResult)}
	batch := func(path string) {
		hash := sha256.Sum256([]byte(path))
		signature := testSignature(t, hash[:], 1)
		require.NoError(t, admission.add(media, &Position{MediaID: 1, Path: path, Size: 1, Signature: signature}))
		require.NoError(t, admission.commit())
	}
	batch("photos/one")
	photos, err := lib.GetByPath(ctx, Root.ID, "Unforged/ABC001/photos")
	require.NoError(t, err)
	kept, err := lib.MkdirAll(ctx, Root.ID, "kept", 0o755)
	require.NoError(t, err)
	one, err := lib.GetByPath(ctx, photos.ID, "one")
	require.NoError(t, err)
	one.ParentID = kept.ID
	require.NoError(t, lib.MoveFile(ctx, one))
	_, err = lib.FileTree().ApplyPrimitive(ctx, treeops.Primitive{Kind: treeops.RemoveEmpty,
		Source: logicalNode(photos, "Unforged/ABC001/photos"), Target: logicalNode(kept, "kept")})
	require.NoError(t, err)

	batch("photos/two")
	requireFileParents(t, db)
	_, err = lib.GetByPath(ctx, Root.ID, "Unforged/ABC001/photos/two")
	require.NoError(t, err)
}

func TestPermanentRemovalKeepsADirectoryThatGotAFile(t *testing.T) {
	// The removal lists a directory of the Trash first and deletes it afterwards. A Restore can put a File
	// into it in between, which the removal does not know.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	directory, err := lib.MkdirAll(ctx, Root.ID, "directory", 0o755)
	require.NoError(t, err)
	listed := &File{ParentID: directory.ID, Name: "listed", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(ctx, listed))
	nodes := []treeops.Node{logicalNode(listed, "directory/listed"), logicalNode(directory, "directory")}
	late := &File{ParentID: directory.ID, Name: "late", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(ctx, late))

	purge := lib.FileTree().(interface {
		Purge(context.Context, []treeops.Node) error
	})
	require.ErrorContains(t, purge.Purge(ctx, nodes), "not empty")
	requireFileParents(t, db)
	require.NoError(t, purge.Purge(ctx, append([]treeops.Node{logicalNode(late, "directory/late")}, nodes...)))
	var left int64
	require.NoError(t, db.Model(ModelFile).Count(&left).Error)
	require.Zero(t, left)
}
