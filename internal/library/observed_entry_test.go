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
		Mode: 0o644}).Error)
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

func TestPublicationGivesEachObservationOfABatchItsOwnFile(t *testing.T) {
	// The names of a batch are looked up together, while none of its originals is recorded yet. Another entry holds
	// the first name, whose next numbered name is that of the second observation, and the third observation has
	// matched the File that stands at the path of the fourth.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	standing, err := newFileImport(db).files([]string{"Unforged/Everyday/a.txt", "Unforged/Everyday/matched.txt"})
	require.NoError(t, err)
	require.NoError(t, db.Create(&FileTrackingKey{FileID: standing["Unforged/Everyday/a.txt"].ID, Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte("elsewhere")}).Error)
	entries := []*ObservedEntry{observedTestEntry("a.1.txt", "1"), observedTestEntry("a.txt", "2"), observedTestEntry("elsewhere.txt", "3"), observedTestEntry("matched.txt", "4")}
	entries[2].FileID = standing["Unforged/Everyday/matched.txt"].ID

	originals, err := lib.AdmitObservations(ctx, location.ID, entries)
	require.NoError(t, err)
	names := make(map[string]int64, len(originals))
	for index, original := range originals {
		require.Equal(t, entries[index].Path, original.Path)
		file, err := lib.GetFile(ctx, original.FileID)
		require.NoError(t, err)
		names[file.Name] = file.ID
	}
	require.Len(t, names, 4)
	require.Equal(t, entries[2].FileID, names["matched.txt"])
	for index, name := range []string{"a.1.txt", "a.2.txt", "matched.txt", "matched.1.txt"} {
		require.Equal(t, names[name], originals[index].FileID, name)
	}
}

func TestPublicationResolvesSharedDirectoriesInEachAttempt(t *testing.T) {
	// New files share directories they do not have yet, and the first attempt of their batch deadlocks
	// after creating some of them.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	entries := []*ObservedEntry{observedTestEntry("a/b/first", "1"), observedTestEntry("a/b/second", "2"), observedTestEntry("a/third", "3")}
	for index, entry := range entries {
		entry.TrackingKeys = []*FileTrackingKey{{Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte{byte(index)}}}
	}
	attempts := deadlockOnce(t, db, "file_tracking_keys")

	originals, err := lib.AdmitObservations(ctx, location.ID, entries)
	require.NoError(t, err)
	require.Len(t, *attempts, 2, "the failed statement and its repeat")

	// Each File sits in the one directory of its path, with its original and its evidence.
	paths := []string{"Unforged/Everyday/a/b/first", "Unforged/Everyday/a/b/second", "Unforged/Everyday/a/third"}
	for index, original := range originals {
		file, err := lib.GetByPath(ctx, Root.ID, paths[index])
		require.NoError(t, err)
		require.NotNil(t, file, paths[index])
		require.Equal(t, file.ID, original.FileID)
	}
	keys, err := lib.ReadFileTrackingKeys(ctx, []int64{originals[0].FileID, originals[1].FileID, originals[2].FileID})
	require.NoError(t, err)
	require.Len(t, keys, 3)
	var directories int64
	require.NoError(t, db.Model(&fileRow{}).Where("kind = ?", entity.FileKind_FILE_KIND_DIRECTORY).Count(&directories).Error)
	require.EqualValues(t, 4, directories)
}
