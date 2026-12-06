package library

import (
	"context"
	"path"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

// saveRegularFileAt creates a regular File at logicalPath, with its missing directories.
func saveRegularFileAt(t *testing.T, lib *Library, logicalPath string) *File {
	t.Helper()
	parent, err := lib.MkdirAll(context.Background(), Root.ID, path.Dir(logicalPath), 0o755)
	require.NoError(t, err)
	file := &File{ParentID: parent.ID, Name: path.Base(logicalPath), Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(context.Background(), file))
	return file
}

func TestLiveAdmissionAttachesToAnUnboundFileAtItsPath(t *testing.T) {
	// Files at the Library paths of five new originals: one free, one whose original lives at
	// another path, one keeping tracking evidence from a vanished original, a directory, and a bound
	// File whose first numbered name holds a free File.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	free := saveRegularFileAt(t, lib, "Unforged/Everyday/dir/free.txt")
	bound := saveRegularFileAt(t, lib, "Unforged/Everyday/dir/bound.txt")
	require.NoError(t, db.Create(&FileLocation{FileID: bound.ID, LocationID: location.ID, Path: "elsewhere/bound.txt", Size: 1, Mode: 0o644}).Error)
	next := saveRegularFileAt(t, lib, "Unforged/Everyday/dir/next.txt")
	require.NoError(t, db.Create(&FileLocation{FileID: next.ID, LocationID: location.ID, Path: "elsewhere/next.txt", Size: 1, Mode: 0o644}).Error)
	nextFree := saveRegularFileAt(t, lib, "Unforged/Everyday/dir/next.1.txt")
	tracked := saveRegularFileAt(t, lib, "Unforged/Everyday/dir/tracked.txt")
	require.NoError(t, db.Create(&FileTrackingKey{FileID: tracked.ID, Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte("vanished")}).Error)
	_, err := lib.MkdirAll(ctx, Root.ID, "Unforged/Everyday/dir/folder.txt", 0o755)
	require.NoError(t, err)

	// A recorded copy of the free File's new content lets reconciliation record it as a version.
	entries := []*ObservedEntry{observedTestEntry("dir/bound.txt", "b"), observedTestEntry("dir/folder.txt", "d"),
		observedTestEntry("dir/free.txt", "f"), observedTestEntry("dir/tracked.txt", "t"), observedTestEntry("dir/next.txt", "n")}
	media := createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "copies")
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "free.txt", Signature: entries[2].Signature, Size: entries[2].Size,
		FileDetail: &entity.PositionFile{Mode: 0o644}}).Error)
	before, err := lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)

	// The free File and the free File at next.1.txt take their new originals; the others give the
	// new original a numbered name.
	originals, err := lib.AdmitObservations(ctx, location.ID, entries)
	require.NoError(t, err)
	require.Equal(t, free.ID, originals[2].FileID)
	require.Equal(t, nextFree.ID, originals[4].FileID)
	for index, name := range map[int]string{0: "bound.1.txt", 1: "folder.1.txt", 3: "tracked.1.txt"} {
		numbered, err := lib.GetByPath(ctx, Root.ID, "Unforged/Everyday/dir/"+name)
		require.NoError(t, err)
		require.NotNil(t, numbered, name)
		require.Equal(t, numbered.ID, originals[index].FileID, name)
	}
	stored, err := lib.ReadFileOriginalsAt(ctx, location.ID, []string{"dir/free.txt", "elsewhere/bound.txt"})
	require.NoError(t, err)
	require.Equal(t, free.ID, stored["dir/free.txt"].FileID)
	require.Equal(t, bound.ID, stored["elsewhere/bound.txt"].FileID, "a bound File keeps its original")
	var versions []*FileVersion
	require.NoError(t, db.Where("file_id = ?", free.ID).Find(&versions).Error)
	require.Len(t, versions, 1)
	require.Equal(t, entries[2].Signature, versions[0].Signature)
	after, err := lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)
	require.NotEqual(t, before.Revision, after.Revision)
}

func TestArchiveRawInputAttachesToAnUnboundFileAtItsPath(t *testing.T) {
	// A raw input finds the File an earlier Archive or admission left at its path, which has no
	// original; once that File has one, the raw input takes a numbered name.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	first, err := lib.CreateArchiveFile(ctx, "set/raw.txt")
	require.NoError(t, err)
	again, err := lib.CreateArchiveFile(ctx, "set/raw.txt")
	require.NoError(t, err)
	require.Equal(t, first.ID, again.ID)

	require.NoError(t, db.Create(&FileLocation{FileID: first.ID, LocationID: location.ID, Path: "raw.txt", Size: 1, Mode: 0o644}).Error)
	numbered, err := lib.CreateArchiveFile(ctx, "set/raw.txt")
	require.NoError(t, err)
	require.NotEqual(t, first.ID, numbered.ID)
	require.Equal(t, "raw.1.txt", numbered.Name)
	require.Equal(t, first.ParentID, numbered.ParentID)

	// A later raw input passes the bound File and attaches to the numbered one.
	later, err := lib.CreateArchiveFile(ctx, "set/raw.txt")
	require.NoError(t, err)
	require.Equal(t, numbered.ID, later.ID)
}
