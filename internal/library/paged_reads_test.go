package library

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/samuelncui/yatm/internal/treeops"
	"github.com/stretchr/testify/require"
)

func TestLibraryPagedReadsDoNotSort(t *testing.T) {
	// A series member with several copies, a directory of Files and originals with signatures.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	media := &Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: "paged", Profile: entity.NewVolumeProfile("", false)}
	media.Profile.Series = &entity.SeriesMemberProfile{}
	require.NoError(t, db.Create(media).Error)
	directory := &File{Name: "directory", Kind: entity.FileKind_FILE_KIND_DIRECTORY}
	createFileRows(t, db, directory)
	var copies []*Position
	var signatures [][]byte
	for index := range 40 {
		hash := sha256.Sum256(fmt.Appendf(nil, "content-%d", index))
		signatures = append(signatures, hash[:])
		file := &File{ParentID: directory.ID, Name: fmt.Sprintf("file-%02d", index)}
		createFileRows(t, db, file)
		require.NoError(t, db.Create(&FileLocation{FileID: file.ID, LocationID: location.ID, Path: "originals/" + file.Name, Signature: hash[:]}).Error)
		copies = append(copies, &Position{MediaID: media.ID, Path: "files/" + file.Name, Signature: hash[:],
			Mode: 0o644, HealthStatus: entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED,
			HealthDetail: &entity.PositionHealthDetail{CheckedAtNs: 1}})
	}
	require.NoError(t, db.Create(copies).Error)

	// Signature candidates are sorted by File: only the originals holding one of the signatures asked for.
	resourcetest.CheckPagedReads(t, db, resourcetest.SortExcuse{
		Plan:   "idx_file_locations_signature (signature=?",
		Reason: "only the originals holding one of the signatures asked for are sorted",
	})

	// Run the work that goes through all copies of a Media or all entries of a directory.
	require.NoError(t, lib.SnapshotMediaPositions(ctx, media.ID, func(*Position) error { return nil }))
	_, err := lib.ReadMediaPositions(ctx, media.ID, []int64{copies[0].ID, copies[1].ID})
	require.NoError(t, err)
	_, _, err = lib.ListPositionsPage(ctx, media.ID, "files/", "", 10)
	require.NoError(t, err)
	_, err = lib.ListMediaFilePositions(ctx, media.ID, "", 10)
	require.NoError(t, err)
	_, _, err = lib.ListMediaPositionsByHealth(ctx, media.ID, []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED,
		entity.PositionHealth_POSITION_HEALTH_DAMAGED}, copies[3].Path, 10)
	require.NoError(t, err)
	_, err = lib.ImportArchivePositionSelection(ctx, nil, &media.ID)
	require.NoError(t, err)
	require.NoError(t, lib.MarkMediaLost(ctx, media.ID))
	require.NoError(t, db.Model(ModelPosition).Where("media_id = ?", media.ID).
		Update("health_status", entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED).Error)
	resolved, err := lib.ResolveDifferences(ctx, media.ID, entity.ScanContentChoice_SCAN_CONTENT_CHOICE_UNSPECIFIED,
		entity.ScanVanishedChoice_SCAN_VANISHED_CHOICE_REMOVE)
	require.NoError(t, err)
	require.EqualValues(t, len(copies), resolved)

	// Search and walk the Library, and match originals by signature.
	for _, parent := range []int64{0, directory.ID} {
		_, err = lib.ListFileRows(ctx, parent, entity.FileScope_FILE_SCOPE_ALL, parent == 0, "file", "", 10)
		require.NoError(t, err)
	}
	require.NoError(t, lib.FileTree().WalkChildren(ctx, treeops.Node{Ref: strconv.FormatInt(directory.ID, 10), Exists: true, Directory: true},
		func(treeops.Node) error { return nil }))
	found, err := lib.SignatureCandidates(ctx, location.ID, signatures, 0, 10)
	require.NoError(t, err)
	require.Len(t, found, 10)

	// Go through the originals of a Location: all of them, below a directory, as a selection and as identical files.
	for _, path := range []string{"", "originals"} {
		require.NoError(t, lib.WalkLocationOriginals(ctx, location.ID, path, func([]*FileLocation) error { return nil }))
		require.NoError(t, lib.WalkOriginalSelections(ctx, []*entity.FileSelection{{Target: &entity.FileSelection_Location{
			Location: &entity.LocationSelection{LocationId: location.ID, Path: path}}}}, func(*File, string) error { return nil }))
	}
	snapshot, err := lib.OpenIdenticalSnapshot(ctx, IdenticalScope{Source: IdenticalLocations, Roots: []IdenticalRoot{{LocationID: location.ID}}})
	require.NoError(t, err)
	require.NoError(t, snapshot.Close())

	// Remove them again.
	require.NoError(t, lib.PublishFileOperation(ctx, &FileOperation{LocationID: location.ID,
		Kind: entity.FileOperationKind_FILE_OPERATION_KIND_REMOVE, SourcePath: "originals/file-00"}))
	removed, err := lib.DeleteLocation(ctx, location.ID, false)
	require.NoError(t, err)
	require.EqualValues(t, len(copies)-1, removed.Originals)
}
