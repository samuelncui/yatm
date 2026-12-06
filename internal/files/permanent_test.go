package files

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

// permanentFixture is a Library directory tree with saved history, deleted into Trash.
type permanentFixture struct {
	*fixture
	directory, nested, first, second, other *library.File
	versions                                []*library.FileVersion
}

func newPermanentFixture(t *testing.T) *permanentFixture {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	lib := f.exe.Lib()
	p := &permanentFixture{fixture: f}
	var err error
	p.directory, err = lib.MkdirAll(ctx, 0, "docs", 0o755)
	require.NoError(t, err)
	p.nested, err = lib.MkdirAll(ctx, p.directory.ID, "nested", 0o755)
	require.NoError(t, err)
	f.write(t, "first.txt", "first")
	f.write(t, "second.txt", "second")
	f.write(t, "other.txt", "other")
	p.first, p.second, p.other = f.original(t, "first.txt"), f.original(t, "second.txt"), f.original(t, "other.txt")
	for file, parent := range map[*library.File]int64{p.first: p.directory.ID, p.second: p.nested.ID} {
		file.ParentID = parent
		require.NoError(t, lib.SaveFile(ctx, file))
	}
	for _, file := range []*library.File{p.first, p.second, p.other} {
		require.NoError(t, f.libDB.Create(&library.FileTag{FileID: file.ID, Tag: "kept"}).Error)
		require.NoError(t, f.libDB.Create(&library.FileTrackingKey{FileID: file.ID, Kind: library.TrackingNative, KeyValue: []byte(file.Name)}).Error)
	}
	for _, saved := range []struct {
		file      *library.File
		signature string
	}{{p.first, "first-1"}, {p.first, "first-2"}, {p.second, "second-1"}, {p.other, "other-1"}} {
		version := &library.FileVersion{FileID: saved.file.ID, Signature: []byte(saved.signature)}
		require.NoError(t, f.libDB.Create(version).Error)
		require.NoError(t, f.libDB.Create(&library.FileVersionArchive{VersionID: version.ID, ArchivedAtNS: 1000 + version.ID}).Error)
		require.NoError(t, f.libDB.Create(&library.Position{MediaID: 1, Signature: []byte(saved.signature), Path: saved.signature}).Error)
		p.versions = append(p.versions, version)
	}
	f.execute(t, &entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{libraryRef(p.directory.ID)}}, nil)
	return p
}

func (p *permanentFixture) rows(t *testing.T, model any, where string, args ...any) int64 {
	t.Helper()
	var count int64
	require.NoError(t, p.libDB.Model(model).Where(where, args...).Count(&count).Error)
	return count
}

func (p *permanentFixture) remove(sources []int64, dryRun, permanent bool, stream *operationStream) error {
	spec := &entity.FileOperationSpec{Kind: opRemove}
	for _, id := range sources {
		spec.Sources = append(spec.Sources, libraryRef(id))
	}
	return (&service{exe: p.exe, permanent: permanent}).execute(spec, dryRun, stream)
}

func TestPermanentDryRunCountsWithoutChanging(t *testing.T) {
	p := newPermanentFixture(t)
	stream := &operationStream{ctx: context.Background()}
	require.NoError(t, p.remove([]int64{p.directory.ID}, true, true, stream))
	summary := stream.summary()
	require.True(t, summary.Dryrun)
	require.EqualValues(t, 2, summary.FileCount)
	require.EqualValues(t, 2, summary.DirectoryCount)
	require.EqualValues(t, 3, summary.VersionCount)
	require.EqualValues(t, 4, summary.TotalItemCount)
	require.EqualValues(t, 4, summary.UnprocessedCount)
	require.Zero(t, summary.SucceededCount)

	// The report lists the selected root between the opening and the completed summary.
	require.Len(t, stream.updates, 3)
	require.Equal(t, entity.FileOperationOutcome_FILE_OPERATION_OUTCOME_UNPROCESSED, stream.updates[1].Entry.Outcome)
	require.True(t, stream.updates[1].Entry.Directory)
	require.Contains(t, stream.updates[1].Entry.SourcePath, "/docs")
	require.Empty(t, stream.updates[1].Entry.Error)
	require.EqualValues(t, 4, p.rows(t, &library.FileVersion{}, "1 = 1"))
	require.EqualValues(t, 3, p.rows(t, &library.FileLocation{}, "1 = 1"))
	require.EqualValues(t, 4, p.rows(t, library.ModelFile, "id IN ?", []int64{p.directory.ID, p.nested.ID, p.first.ID, p.second.ID}))

	// Selecting an entry and its descendant counts each once.
	stream = &operationStream{ctx: context.Background()}
	require.NoError(t, p.remove([]int64{p.directory.ID, p.first.ID}, true, true, stream))
	require.EqualValues(t, 2, stream.summary().FileCount)
	require.EqualValues(t, 3, stream.summary().VersionCount)
	require.Len(t, stream.updates, 3)

	// A dry run without the option reports no counts.
	stream = &operationStream{ctx: context.Background()}
	require.NoError(t, p.remove([]int64{p.other.ID}, true, false, stream))
	require.Zero(t, stream.summary().FileCount+stream.summary().DirectoryCount+stream.summary().VersionCount)
}

func TestPermanentDeleteRemovesExactlyTheSelectedRecords(t *testing.T) {
	p := newPermanentFixture(t)
	stream := &operationStream{ctx: context.Background()}
	require.NoError(t, p.remove([]int64{p.directory.ID}, false, true, stream))
	summary := stream.summary()
	require.EqualValues(t, 4, summary.SucceededCount)
	require.Zero(t, summary.FailedCount)

	// The opening summary counts the subtree it then reports entry by entry, children first, each
	// entry as itself; the dry run's counts stay absent.
	require.EqualValues(t, 4, stream.updates[0].Summary.TotalItemCount)
	require.EqualValues(t, 4, stream.updates[0].Summary.UnprocessedCount)
	require.Len(t, stream.updates, 6)
	for index, update := range stream.updates[1:5] {
		require.EqualValues(t, index+1, update.Entry.Id)
		require.Equal(t, update.Entry.SourcePath, update.Entry.TargetPath)
		require.NotNil(t, update.Entry.FileId)
	}
	require.EqualValues(t, p.directory.ID, stream.updates[4].Entry.GetFileId())
	require.True(t, summary.Completed)
	require.Zero(t, summary.UnprocessedCount)
	require.Zero(t, summary.FileCount+summary.DirectoryCount+summary.VersionCount)

	// The entries, their history, tags, Notes and associations are gone.
	removed := []int64{p.directory.ID, p.nested.ID, p.first.ID, p.second.ID}
	require.Zero(t, p.rows(t, library.ModelFile, "id IN ?", removed))
	require.Zero(t, p.rows(t, &library.FileVersion{}, "file_id IN ?", removed))
	require.Zero(t, p.rows(t, &library.FileVersionArchive{}, "version_id IN ?", []int64{p.versions[0].ID, p.versions[1].ID, p.versions[2].ID}))
	require.Zero(t, p.rows(t, library.ModelFileTag, "file_id IN ?", removed))
	require.Zero(t, p.rows(t, &library.FileLocation{}, "file_id IN ?", removed))
	require.Zero(t, p.rows(t, &library.FileTrackingKey{}, "file_id IN ?", removed))

	// Everything else stays: other Files and their history, Media inventory, the originals on disk
	// and the Trash container that held the selection.
	require.EqualValues(t, 1, p.rows(t, library.ModelFile, "id = ?", p.other.ID))
	require.EqualValues(t, 1, p.rows(t, &library.FileVersion{}, "file_id = ?", p.other.ID))
	require.EqualValues(t, 1, p.rows(t, &library.FileVersionArchive{}, "version_id = ?", p.versions[3].ID))
	require.EqualValues(t, 1, p.rows(t, library.ModelFileTag, "file_id = ?", p.other.ID))
	require.EqualValues(t, 1, p.rows(t, &library.FileLocation{}, "file_id = ?", p.other.ID))
	require.EqualValues(t, 4, p.rows(t, &library.Position{}, "1 = 1"))
	for _, name := range []string{"first.txt", "second.txt", "other.txt"} {
		require.FileExists(t, filepath.Join(p.root, name))
	}
	require.EqualValues(t, 1, p.rows(t, library.ModelFile, "id = ?", library.TrashFileID))
}

func TestPermanentDeleteRejections(t *testing.T) {
	p := newPermanentFixture(t)
	ctx := context.Background()
	ancestors, err := p.exe.Lib().ReadFileAncestors(ctx, p.directory.ID)
	require.NoError(t, err)
	plain := &library.File{Name: "plain.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, p.exe.Lib().SaveFile(ctx, plain))

	for _, test := range []struct {
		name      string
		sources   []int64
		permanent bool
		message   string
	}{
		{"inside Trash without permanent", []int64{p.directory.ID}, false, "deleting from Trash is permanent"},
		{"permanent outside Trash", []int64{plain.ID}, true, "only to entries inside Trash"},
		{"mixed selection", []int64{plain.ID, p.directory.ID}, true, "only to entries inside Trash"},
		{"Trash itself", []int64{library.TrashFileID}, true, "Trash cannot be moved or removed"},
		{"Trash itself without permanent", []int64{library.TrashFileID}, false, "Trash cannot be moved or removed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, dryRun := range []bool{false, true} {
				stream := &operationStream{ctx: ctx}
				require.ErrorContains(t, p.remove(test.sources, dryRun, test.permanent, stream), test.message)
				require.Empty(t, stream.updates)
			}
			require.EqualValues(t, 1, p.rows(t, library.ModelFile, "id = ?", p.directory.ID))
		})
	}

	// A container ahead of the selection can be deleted too, but Trash's own record cannot.
	require.NotEmpty(t, ancestors)
	stream := &operationStream{ctx: ctx}
	require.NoError(t, p.remove([]int64{ancestors[2].ID}, true, true, stream))
	require.EqualValues(t, 5, stream.summary().FileCount+stream.summary().DirectoryCount)
}

func TestPermanentDeleteIsRejectedForLocationEntries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.write(t, "plain.txt", "plain")
	f.write(t, "removed.txt", "removed")
	removed := f.execute(t, &entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{f.ref(t, "removed.txt")}}, nil)
	content := removed.updates[1].Entry.TargetPath

	// Location Trash content is deleted by hand, with or without the option; nothing else takes it.
	for _, name := range []string{content, "plain.txt"} {
		for _, permanent := range []bool{true, false} {
			err := (&service{exe: f.exe, permanent: permanent}).execute(&entity.FileOperationSpec{Kind: opRemove, Sources: []*entity.FileOperationRef{f.ref(t, name)}}, false, &operationStream{ctx: ctx})
			if name == "plain.txt" && !permanent {
				require.NoError(t, err)
				continue
			}
			require.Error(t, err)
		}
	}
	require.FileExists(t, filepath.Join(f.root, content))
}
