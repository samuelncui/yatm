package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library/librarytest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func restorePublicationFixture(t *testing.T) (*gorm.DB, *Library, *Location, *File, *RestorePublication) {
	t.Helper()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	file := &File{Name: "photo.jpg", Note: "Keep source annotations", Kind: entity.FileKind_FILE_KIND_REGULAR}
	createFileRows(t, db, file)
	require.NoError(t, db.Create(&FileTag{FileID: file.ID, Tag: "important"}).Error)
	hash := sha256.Sum256([]byte("saved"))
	date := int64(1234)
	version := &FileVersion{FileID: file.ID, Signature: testSignature(t, hash[:], 5), Size: 5, Mode: 0640, MtimeNS: 2000000001,
		FirstArchivedAtNS: &date, LastArchivedAtNS: &date}
	require.NoError(t, db.Create(version).Error)
	publication := &RestorePublication{Reconnect: true, ParentID: file.ParentID, Name: file.Name,
		Result: RestoreResult{SourceFileID: file.ID, SourceVersionID: version.ID,
			LocationID: location.ID, Path: "recovered/photo.jpg", Signature: version.Signature,
			ExpectedSize: 5, ActualSignature: testSignature(t, hash[:], 5), ActualSize: 5},
		Original: &FileLocation{Size: 5, Mode: 0640, MtimeNS: version.MtimeNS, Signature: version.Signature}}
	return db, lib, location, file, publication
}

// publishOne publishes one restored output.
func publishOne(ctx context.Context, lib *Library, publication *RestorePublication) (*RestoreResult, error) {
	results, err := lib.PublishRestore(ctx, publication)
	if err != nil {
		return nil, err
	}
	return results[0], nil
}

func TestRestorePublicationReconnectsOneObservationWithoutClaimingFullScan(t *testing.T) {
	ctx := context.Background()
	db, lib, location, file, publication := restorePublicationFixture(t)
	result, err := publishOne(ctx, lib, publication)
	require.NoError(t, err)
	require.Equal(t, RestoreReconnected, result.Outcome)
	require.Equal(t, file.ID, result.ResultFileID)
	original, err := readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	current, err := lib.GetLocation(ctx, location.ID)
	require.NoError(t, err)
	require.Equal(t, location.ID, original.LocationID)
	require.Greater(t, current.Revision, location.Revision)
	require.Equal(t, "recovered/photo.jpg", original.Path)
	librarytest.RequirePathTrees(t, db)
	require.False(t, db.Migrator().HasTable("location_directories"))

	// Repeating a publication reports the actual occupied target, without a receipt table.
	_, err = publishOne(ctx, lib, publication)
	require.ErrorContains(t, err, "already linked")
	require.False(t, db.Migrator().HasTable("restore_results"))
	var count int64
	require.NoError(t, db.Model(ModelFile).Count(&count).Error)
	require.EqualValues(t, 1, count)

}

func TestRestorePublicationExistingBindingCreatesIndependentFile(t *testing.T) {
	ctx := context.Background()
	db, lib, location, file, publication := restorePublicationFixture(t)
	// Even an old, unverified observation prevents replacing the File's existing original.
	require.NoError(t, db.Create(&FileLocation{FileID: file.ID, LocationID: location.ID, Path: "old/photo.jpg", Size: 9, Mode: 0644}).Error)
	result, err := publishOne(ctx, lib, publication)
	require.NoError(t, err)
	require.Equal(t, RestoreNewFile, result.Outcome)
	require.NotEqual(t, file.ID, result.ResultFileID)
	created, err := lib.GetFile(ctx, result.ResultFileID)
	require.NoError(t, err)
	require.Equal(t, entity.NumberedName(file.Name, 1), created.Name)
	require.Empty(t, created.Note)
	var tags []FileTag
	require.NoError(t, db.Where("file_id = ?", created.ID).Find(&tags).Error)
	require.Empty(t, tags)
	versions, _, err := lib.ListFileVersions(ctx, created.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, publication.Result.Signature, versions[0].Signature)
	require.EqualValues(t, 1234, *versions[0].FirstArchivedAtNS)
	previous, err := readOriginal(ctx, lib, file.ID)
	require.NoError(t, err)
	require.Equal(t, "old/photo.jpg", previous.Path)
	untouched, err := lib.GetFile(ctx, file.ID)
	require.NoError(t, err)
	require.Equal(t, file.Note, untouched.Note)
}

func TestRestorePublicationKeepsIgnoredAndDamagedOutputsUnlinked(t *testing.T) {
	for _, test := range []struct {
		name             string
		ignored, damaged bool
		outcome          RestoreOutcome
	}{
		{"ignored ancestor", true, false, RestoreIgnored},
		{"complete damaged bytes", false, true, RestoreDamaged},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db, lib, location, file, publication := restorePublicationFixture(t)
			if test.ignored {
				location.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "recovered/\n!recovered/photo.jpg\n"}
				_, err := lib.UpdateLocation(ctx, location)
				require.NoError(t, err)
			}
			if test.damaged {
				hash := sha256.Sum256([]byte("damaged"))
				publication.Result.ActualSignature, publication.Result.ActualSize = testSignature(t, hash[:], 7), 7
				publication.Result.Outcome = RestoreDamaged
			}
			publication.Original = nil // These outcomes require no executable file observation.
			result, err := publishOne(ctx, lib, publication)
			require.NoError(t, err)
			require.Equal(t, test.outcome, result.Outcome)
			require.Zero(t, result.ResultFileID)
			original, err := readOriginal(ctx, lib, file.ID)
			require.NoError(t, err)
			require.Nil(t, original)
			var count int64
			require.NoError(t, db.Model(ModelFile).Count(&count).Error)
			require.EqualValues(t, 1, count)
		})
	}
}

func TestRestorePublicationRejectsOwnedOutputAtomically(t *testing.T) {
	ctx := context.Background()
	db, lib, location, file, publication := restorePublicationFixture(t)
	require.NoError(t, db.Create(&FileLocation{FileID: file.ID, LocationID: location.ID, Path: publication.Result.Path, Mode: 0644}).Error)
	_, err := publishOne(ctx, lib, publication)
	require.ErrorContains(t, err, "already linked")
	require.ErrorIs(t, err, ErrRestoreRefused)
	var count int64
	require.NoError(t, db.Model(ModelFile).Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestRestorePublicationNumbersNamesInOrder(t *testing.T) {
	// The outputs of a page take their names one after the other, also those whose own name looks like a numbered one.
	ctx := context.Background()
	db, lib, _, _, publication := restorePublicationFixture(t)
	for _, name := range []string{"a.txt", "a.1.1.txt"} {
		require.NoError(t, createFileRow(db, &File{ParentID: publication.ParentID, Name: name}))
	}
	var page []*RestorePublication
	for index, name := range []string{"a.txt", "a.1.txt", "a.1.txt", "A.txt"} {
		one := *publication
		one.Reconnect, one.Name, one.Tracking, one.Result.Path = false, name, nil, fmt.Sprintf("output%d", index)
		page = append(page, &one)
	}
	results, err := lib.PublishRestore(ctx, page...)
	require.NoError(t, err)
	var names []string
	for _, result := range results {
		file, err := lib.GetFile(ctx, result.ResultFileID)
		require.NoError(t, err)
		names = append(names, file.Name)
	}
	require.Equal(t, []string{"a.1.txt", "a.1.2.txt", "a.1.3.txt", "A.txt"}, names)
}

func TestRestorePublicationOfAPageSeesWhatItPublishedBefore(t *testing.T) {
	// One statement answers for all outputs of a page, so each has to see the ones ahead of it: the first takes the
	// File back, and the others become new Files with numbered names and their own evidence.
	ctx := context.Background()
	db, lib, location, file, publication := restorePublicationFixture(t)
	at := func(path string) *RestorePublication {
		one := *publication
		one.Result.Path = path
		one.Tracking = []*FileTrackingKey{{Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte(path)}}
		return &one
	}
	require.NoError(t, db.Create(&FileTrackingKey{FileID: file.ID, Kind: TrackingNative, Scope: "filesystem", KeyValue: []byte("before")}).Error)
	statements := 0
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:count", func(*gorm.DB) { statements++ }))
	results, err := lib.PublishRestore(ctx, at("a/b/one"), at("a/b/two"), at("a/three"))
	require.NoError(t, err)
	page := statements
	require.Equal(t, []RestoreOutcome{RestoreReconnected, RestoreNewFile, RestoreNewFile}, []RestoreOutcome{results[0].Outcome, results[1].Outcome, results[2].Outcome})
	for index, name := range []string{"photo.jpg", "photo.1.jpg", "photo.2.jpg"} {
		restored, err := lib.GetFile(ctx, results[index].ResultFileID)
		require.NoError(t, err)
		require.Equal(t, name, restored.Name)
		original, err := readOriginal(ctx, lib, restored.ID)
		require.NoError(t, err)
		require.Equal(t, results[index].Path, original.Path)
		keys, err := lib.ReadFileTrackingKeys(ctx, []int64{restored.ID})
		require.NoError(t, err)
		require.Len(t, keys[restored.ID], 1)
		require.Equal(t, results[index].Path, string(keys[restored.ID][0].KeyValue))
		versions, _, err := lib.ListFileVersions(ctx, restored.ID, 0, 10)
		require.NoError(t, err)
		require.Len(t, versions, 1)
		require.EqualValues(t, 1234, *versions[0].FirstArchivedAtNS)
	}
	librarytest.RequirePathTrees(t, db)

	// Neither the path of another output nor one below it is free, and then nothing of the page is published.
	for _, second := range []string{"b/file", "b/file/below"} {
		_, err := lib.PublishRestore(ctx, at("b/file"), at(second))
		require.ErrorIs(t, err, ErrRestoreRefused, second)
	}
	var originals int64
	require.NoError(t, db.Model(&FileLocation{}).Where("location_id = ? AND is_dir = ?", location.ID, false).Count(&originals).Error)
	require.EqualValues(t, 3, originals)

	// A longer page asks for more names of new Files, and for nothing else.
	statements = 0
	longer := make([]*RestorePublication, 0, 20)
	for index := range cap(longer) {
		one := at(fmt.Sprintf("c/%02d", index))
		one.Name = fmt.Sprintf("new-%02d", index)
		longer = append(longer, one)
	}
	_, err = lib.PublishRestore(ctx, longer...)
	require.NoError(t, err)
	require.LessOrEqual(t, statements, page+len(longer))
}

func TestRestorePublicationRefusesAFileWithoutItsLogicalDirectory(t *testing.T) {
	// The File and its directory were removed after the Job froze them, so nothing says where the new one goes.
	ctx := context.Background()
	db, lib, _, file, publication := restorePublicationFixture(t)
	publication.ParentID = file.ID + 100
	publication.Version = &FileVersion{ID: publication.Result.SourceVersionID, FileID: file.ID, Signature: publication.Result.Signature, Size: 5, Mode: 0640}
	require.NoError(t, db.Where("file_id = ?", file.ID).Delete(&FileVersion{}).Error)
	_, err := publishOne(ctx, lib, publication)
	require.ErrorIs(t, err, ErrRestoreRefused)

	// The Library itself failing is not a refusal of this output.
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = publishOne(ctx, lib, publication)
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrRestoreRefused)
}

func testSignature(t *testing.T, hash []byte, size int64) []byte {
	t.Helper()
	signature, err := entity.NewFileSignature(hash, size)
	require.NoError(t, err)
	return signature
}
