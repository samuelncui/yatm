package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type organizationFixture struct {
	f       *fixture
	logical bool
}

func (f organizationFixture) file(t *testing.T, name string) *entity.FileOperationRef {
	t.Helper()
	if !f.logical {
		f.f.write(t, name, "payload")
		return f.f.ref(t, name)
	}
	parent, err := f.f.exe.Lib().MkdirAll(context.Background(), 0, path.Dir(name), fs.ModePerm)
	require.NoError(t, err)
	file := &library.File{ParentID: parent.ID, Name: path.Base(name), Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, f.f.exe.Lib().SaveFile(context.Background(), file))
	return libraryRef(file.ID)
}

func (f organizationFixture) dir(t *testing.T, name string) *entity.FileOperationRef {
	t.Helper()
	if !f.logical {
		require.NoError(t, os.MkdirAll(filepath.Join(f.f.root, name), 0755))
		return f.f.ref(t, name)
	}
	if name == "" {
		return libraryRef(0)
	}
	dir, err := f.f.exe.Lib().MkdirAll(context.Background(), 0, name, fs.ModePerm)
	require.NoError(t, err)
	return libraryRef(dir.ID)
}

func (f organizationFixture) ref(t *testing.T, name string) *entity.FileOperationRef {
	t.Helper()
	if !f.logical {
		return f.f.ref(t, name)
	}
	file, err := f.f.exe.Lib().GetByPath(context.Background(), 0, name)
	require.NoError(t, err)
	require.NotNil(t, file)
	return libraryRef(file.ID)
}

func (f organizationFixture) exists(t *testing.T, name string, want bool) {
	t.Helper()
	require.Equal(t, want, f.has(t, name), name)
}

func (f organizationFixture) has(t *testing.T, name string) bool {
	t.Helper()
	if !f.logical {
		_, err := os.Lstat(filepath.Join(f.f.root, name))
		return err == nil
	}
	file, err := f.f.exe.Lib().GetByPath(context.Background(), 0, name)
	require.NoError(t, err)
	return file != nil
}

func TestOrganizationStoreContract(t *testing.T) {
	for _, logical := range []bool{false, true} {
		for _, scenario := range []string{"merge", "conflict", "same location", "nested name", "overlap", "pagination"} {
			t.Run(fmt.Sprintf("library=%t/%s", logical, scenario), func(t *testing.T) {
				// Both real adapters receive the same public operation and assert the same tree rules.
				f := organizationFixture{f: setup(t), logical: logical}
				f.file(t, "from/folder/a")
				f.file(t, "to/folder/b")
				source, target := f.ref(t, "from/folder"), f.ref(t, "to")
				spec := &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{source}, Destination: target}
				switch scenario {
				case "conflict":
					f.file(t, "to/folder/a")
				case "same location":
					spec.Destination = f.ref(t, "from")
				case "nested name":
					spec.Name = "new/deep/folder"
				case "overlap":
					spec.Sources = []*entity.FileOperationRef{f.ref(t, "from/folder/a"), source, source}
				case "pagination":
					for i := 0; i < 135; i++ {
						f.file(t, fmt.Sprintf("from/folder/n%03d", i))
					}
					spec.Sources = []*entity.FileOperationRef{f.ref(t, "from/folder")}
				}
				if !logical {
					spec.Destination = f.ref(t, spec.Destination.GetLocation().Path)
				}
				stream := f.f.execute(t, spec, nil)

				// A taken file name moves to the next numbered name instead of failing.
				if scenario == "conflict" {
					require.Zero(t, stream.summary().FailedCount)
					f.exists(t, "from/folder", false)
					f.exists(t, "to/folder/a", true)
					f.exists(t, "to/folder/a.1", true)
					f.exists(t, "to/folder/b", true)
					return
				}
				require.Zero(t, stream.summary().FailedCount)
				require.Zero(t, stream.summary().UnprocessedCount)
				if scenario == "same location" {
					f.exists(t, "from/folder/a", true)
					return
				}
				if scenario == "nested name" {
					f.exists(t, "to/new/deep/folder/a", true)
					return
				}
				f.exists(t, "from/folder", false)
				f.exists(t, "to/folder/a", true)
				f.exists(t, "to/folder/b", true)
				if scenario == "pagination" {
					f.exists(t, "to/folder/n134", true)
				}
			})
		}
	}
}

func TestMoveNumbersTakenNamesAcrossKinds(t *testing.T) {
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("library=%t", logical), func(t *testing.T) {
			// Two same-named sources, a directory occupying their name, and a directory over a file
			// all take the next numbered name; none fails.
			f := organizationFixture{f: setup(t), logical: logical}
			first, second := f.file(t, "from/x/a.txt"), f.file(t, "from/y/a.txt")
			f.file(t, "from/d/child")
			directory := f.ref(t, "from/d")
			f.dir(t, "to/a.txt")
			f.file(t, "to/d")
			destination := f.ref(t, "to")
			if !logical {
				destination = f.f.ref(t, "to")
			}
			stream := f.f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
				Sources: []*entity.FileOperationRef{first, second, directory}, Destination: destination}, nil)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			for name, want := range map[string]bool{
				"to/a.txt": true, "to/a.1.txt": true, "to/a.2.txt": true, "to/d": true, "to/d.1/child": true,
				"from/x/a.txt": false, "from/y/a.txt": false, "from/d": false,
			} {
				f.exists(t, name, want)
			}
		})
	}
}

func TestMoveNumbersAgainstNamesPlannedByTheSameSelection(t *testing.T) {
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("library=%t", logical), func(t *testing.T) {
			// Merging folder{a.txt,a.1.txt} into a folder holding a.txt must not plan two moves to a.1.txt.
			f := organizationFixture{f: setup(t), logical: logical}
			f.file(t, "from/folder/a.txt")
			f.file(t, "from/folder/a.1.txt")
			f.file(t, "to/folder/a.txt")
			source, destination := f.ref(t, "from/folder"), f.ref(t, "to")
			stream := f.f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
				Sources: []*entity.FileOperationRef{source}, Destination: destination}, nil)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			for name, want := range map[string]bool{"to/folder/a.txt": true, "to/folder/a.1.txt": true, "from/folder": false} {
				f.exists(t, name, want)
			}
			// The source listing order decides which moved file keeps a.1.txt; the other is numbered past it.
			require.NotEqual(t, f.has(t, "to/folder/a.1.1.txt"), f.has(t, "to/folder/a.2.txt"))
		})
	}
}

func TestMoveMergesDirectoryIntoNumberedDirectory(t *testing.T) {
	for _, logical := range []bool{false, true} {
		t.Run(fmt.Sprintf("library=%t", logical), func(t *testing.T) {
			// A directory whose name is held by a file merges into the existing directory d.1.
			f := organizationFixture{f: setup(t), logical: logical}
			f.file(t, "from/d/child")
			f.file(t, "to/d")
			f.file(t, "to/d.1/kept")
			source, destination := f.ref(t, "from/d"), f.ref(t, "to")
			stream := f.f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
				Sources: []*entity.FileOperationRef{source}, Destination: destination}, nil)
			require.Zero(t, stream.summary().FailedCount)
			require.Zero(t, stream.summary().UnprocessedCount)
			for name, want := range map[string]bool{
				"to/d.1/child": true, "to/d.1/kept": true, "to/d.2": false, "from/d": false,
			} {
				f.exists(t, name, want)
			}
		})
	}
}

func TestMergedPhysicalDirectoryPreservesTargetOriginals(t *testing.T) {
	// The destination original is independent and must survive another directory's merge.
	f := setup(t)
	f.write(t, "from/folder/a", "a")
	f.write(t, "to/folder/b", "b")
	from, to := f.original(t, "from/folder/a"), f.original(t, "to/folder/b")
	stream := f.execute(t, &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		Sources: []*entity.FileOperationRef{f.ref(t, "from/folder")}, Destination: f.ref(t, "to")}, nil)
	require.Zero(t, stream.summary().FailedCount)
	for _, test := range []struct {
		id   int64
		path string
	}{{from.ID, "to/folder/a"}, {to.ID, "to/folder/b"}} {
		original, err := readOriginal(context.Background(), f.exe.Lib(), test.id)
		require.NoError(t, err)
		require.Equal(t, test.path, original.Path)
	}
}

func TestOrganizationCopyIsRejected(t *testing.T) {
	f := setup(t)
	f.write(t, "source", "untouched")
	stream := &operationStream{ctx: context.Background()}
	err := (&service{exe: f.exe}).executeRequest(&operationRequest{Spec: &entity.FileOperationSpec{
		Kind: entity.FileOperationKind(99), Sources: []*entity.FileOperationRef{f.ref(t, "source")}, Destination: f.ref(t, ""), Name: "copy"}}, stream)
	require.ErrorContains(t, err, "unsupported")
	require.Empty(t, stream.updates)
	require.NoFileExists(t, filepath.Join(f.root, "copy"))
}

func TestLibraryInterruptedMoveKeepsSettledPrimitivesAndContinues(t *testing.T) {
	// Each primitive commits on its own: a later failure keeps the directory already created and
	// reports it, and repeating the request reuses it and finishes the move.
	f := organizationFixture{f: setup(t), logical: true}
	source := f.file(t, "source.txt")
	created := 0
	require.NoError(t, f.f.libDB.Callback().Create().Before("gorm:create").Register("reject-deep-directory", func(tx *gorm.DB) {
		if tx.Statement.Table != "files" {
			return
		}
		created++
		if created == 2 {
			tx.AddError(errors.New("injected directory failure"))
		}
	}))
	spec := &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE,
		Sources: []*entity.FileOperationRef{source}, Destination: libraryRef(0), Name: "new/deep/renamed.txt"}
	stream := f.f.execute(t, spec, nil)
	require.EqualValues(t, 1, stream.summary().SucceededCount)
	require.EqualValues(t, 1, stream.summary().FailedCount)
	require.EqualValues(t, 1, stream.summary().UnprocessedCount)
	require.NotNil(t, stream.updates[1].Entry.FileId)
	f.exists(t, "new", true)
	f.exists(t, "new/deep", false)
	f.exists(t, "source.txt", true)

	stream = f.f.execute(t, spec, nil)
	require.EqualValues(t, 2, stream.summary().SucceededCount)
	require.Zero(t, stream.summary().FailedCount)
	f.exists(t, "source.txt", false)
	moved, err := f.f.exe.Lib().GetByPath(context.Background(), 0, "new/deep/renamed.txt")
	require.NoError(t, err)
	require.Equal(t, source.GetFileId(), moved.ID)
}

func TestPhysicalMergeStreamsEachPrimitiveBeforeContinuing(t *testing.T) {
	// The operation's context ending after the first result, as on server shutdown, stops the rest
	// of the same selected tree; a caller's disconnect never ends that context.
	f := setup(t)
	f.write(t, "from/folder/a", "a")
	f.write(t, "from/folder/b", "b")
	f.write(t, "to/folder/c", "c")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var moved string
	stream := &operationStream{ctx: ctx, onSend: func(update *entity.FileOperationResult) error {
		if update.Entry != nil {
			moved = filepath.Base(update.Entry.SourcePath)
			cancel()
		}
		return nil
	}}
	err := (&service{exe: f.exe}).executeRequest(&operationRequest{Spec: &entity.FileOperationSpec{Kind: entity.FileOperationKind_FILE_OPERATION_KIND_MOVE, Sources: []*entity.FileOperationRef{f.ref(t, "from/folder")}, Destination: f.ref(t, "to")}}, stream)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, []string{"a", "b"}, moved)
	other := "a"
	if moved == "a" {
		other = "b"
	}
	require.FileExists(t, filepath.Join(f.root, "to/folder", moved))
	require.FileExists(t, filepath.Join(f.root, "from/folder", other))
	require.NoFileExists(t, filepath.Join(f.root, "to/folder", other))
}
