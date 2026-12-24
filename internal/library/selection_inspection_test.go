package library

import (
	"context"
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestSelectionInspectionCountsWholeTreeWithoutContentReads(t *testing.T) {
	// Published metadata may remain browsable when its actual source directory does not exist.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	location, err := lib.PublishAnalyzed(ctx, location.ID, func(_ context.Context, yield func(*ObservedEntry) error) error {
		for index := 0; index < 125; index++ {
			if err := yield(&ObservedEntry{Path: fmt.Sprintf("%03d.txt", index), Size: 2, Mode: 0644, MtimeNS: 1}); err != nil {
				return err
			}
		}
		return nil
	}, nil, nil)
	require.NoError(t, err)
	archived := &File{Name: "archived-only.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(ctx, archived))
	version := &FileVersion{FileID: archived.ID, Signature: []byte("lost-copy"), Size: 7}
	require.NoError(t, db.Create(version).Error)
	selection := &entity.FileSelection{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: Root.ID}}, Scope: entity.FileScope_FILE_SCOPE_ALL}

	// Repeated roots do not multiply totals; Files without originals are reported but omitted.
	reply, err := lib.InspectSelection(ctx, &entity.SelectionInspection{Selections: []*entity.FileSelection{selection, selection}})
	require.NoError(t, err)
	require.EqualValues(t, 125, reply.FileCount)
	require.EqualValues(t, 250, reply.TotalBytes)
	require.EqualValues(t, 1, reply.MissingOriginalCount)
	require.Zero(t, reply.UnknownSizeFileCount)
	require.Zero(t, reply.MissingCopyCount)
	require.Len(t, reply.Selections, 2)
	require.NoDirExists(t, location.RootPath, "review does not probe or create filesystem content")

	// Explicit versions and default directory versions deduplicate by version identity, not File identity.
	saved := &entity.FileSelection{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: Root.ID}}, Scope: entity.FileScope_FILE_SCOPE_SAVED}
	restored, err := lib.InspectSelection(ctx, &entity.SelectionInspection{
		Restore: true, Selections: []*entity.FileSelection{saved}, FileVersionIds: []int64{version.ID, version.ID},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, restored.FileCount)
	require.EqualValues(t, 7, restored.TotalBytes)
	require.EqualValues(t, 1, restored.MissingCopyCount)

	// A configuration change keeps existing associations and their estimate.
	location.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "future/"}
	_, err = lib.UpdateLocation(ctx, location)
	require.NoError(t, err)
	reply, err = lib.InspectSelection(ctx, &entity.SelectionInspection{Selections: []*entity.FileSelection{selection}})
	require.NoError(t, err)
	require.EqualValues(t, 125, reply.FileCount)
	require.EqualValues(t, 1, reply.MissingOriginalCount)
}

func TestArchiveEstimateCountsTheFilesOfTheSelectionWalk(t *testing.T) {
	// A tree of three levels in which some Files are saved, some have an original, some originals have unknown
	// content or size, and some content is on one Media or on two of them.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	media := []*Media{createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "first"), createParityMedia(t, lib, entity.MediaKind_MEDIA_KIND_VOLUME, "second")}
	directories := []*File{{ID: Root.ID}}
	for level, parent := range []int{0, 1, 2, 0} {
		directory := &File{Name: fmt.Sprintf("level-%d", level), ParentID: directories[parent].ID, Kind: entity.FileKind_FILE_KIND_DIRECTORY}
		createFileRows(t, db, directory)
		directories = append(directories, directory)
	}
	var savedLeaf, unsavedLeaf int64
	for index := range 60 {
		file := &File{Name: fmt.Sprintf("file-%02d", index), ParentID: directories[index%len(directories)].ID}
		createFileRows(t, db, file)
		switch index {
		case 57:
			savedLeaf = file.ID
		case 47:
			unsavedLeaf = file.ID
		}
		if index%3 == 0 {
			require.NoError(t, db.Create(&FileVersion{FileID: file.ID, Signature: []byte("saved")}).Error)
		}
		if index%4 == 0 {
			continue
		}
		original := &FileLocation{FileID: file.ID, LocationID: location.ID, Path: file.Name, Size: int64(index), Signature: []byte(file.Name)}
		if index%7 == 0 {
			original.Size, original.Signature = -1, nil
		}
		require.NoError(t, db.Create(original).Error)
		for copies := range index % 3 {
			health := entity.PositionHealth_POSITION_HEALTH_HEALTHY
			if index%10 == 5 {
				health = entity.PositionHealth_POSITION_HEALTH_DAMAGED
			}
			require.NoError(t, db.Create(&Position{MediaID: media[copies].ID, Path: file.Name, Signature: []byte(file.Name), HealthStatus: health}).Error)
		}
	}
	require.NoError(t, trashFiles(ctx, lib, directories[4].ID))
	root := func(id int64, scope entity.FileScope) *entity.FileSelection {
		return &entity.FileSelection{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: id}}, Scope: scope}
	}
	const all, saved = entity.FileScope_FILE_SCOPE_ALL, entity.FileScope_FILE_SCOPE_SAVED
	for name, roots := range map[string][]*entity.FileSelection{
		"everything":                  {root(Root.ID, all)},
		"everything saved":            {root(Root.ID, saved)},
		"nested, the inner one first": {root(directories[2].ID, all), root(directories[1].ID, all)},
		"saved inside all":            {root(directories[2].ID, saved), root(directories[1].ID, all)},
		"all inside saved":            {root(directories[2].ID, all), root(directories[1].ID, saved)},
		"a File in its directory":     {root(unsavedLeaf, all), root(directories[2].ID, saved)},
		"single Files":                {root(savedLeaf, saved), root(unsavedLeaf, saved)},
	} {
		t.Run(name, func(t *testing.T) {
			var ids []int64
			require.NoError(t, lib.WalkOriginalSelections(ctx, roots, func(file *File, _ string) error {
				ids = append(ids, file.ID)
				return nil
			}))
			facts, err := lib.ReadFileFacts(ctx, ids, false, false)
			require.NoError(t, err)
			want := &entity.SelectionInspectionResult{Selections: roots}
			originals := make([]*FileLocation, 0, len(ids))
			for _, id := range ids {
				original := facts[id].Original
				originals = append(originals, original)
				switch {
				case original == nil:
					want.MissingOriginalCount++
				case original.Size < 0:
					want.FileCount, want.UnknownSizeFileCount = want.FileCount+1, want.UnknownSizeFileCount+1
				default:
					want.FileCount, want.TotalBytes = want.FileCount+1, want.TotalBytes+original.Size
				}
			}
			for _, target := range []uint32{1, 2} {
				reached, err := lib.CountReachedContent(ctx, originals, target)
				require.NoError(t, err)
				want.SkippedTargetReachedCount = &reached
				got, err := lib.InspectSelection(ctx, &entity.SelectionInspection{Selections: roots, TargetMediaCount: &target})
				require.NoError(t, err)
				require.True(t, proto.Equal(want, got), "want %v\ngot  %v", want, got)
			}
		})
	}
}

func TestRestoreEstimateUsesHealthAndReportsIgnoredOutputs(t *testing.T) {
	// A damaged physical copy is retained inventory, not a default Restore candidate.
	ctx := context.Background()
	db, lib := newTestLibrary(t)
	location := locationTestSource(t, lib)
	location.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: "output/\n!output/saved.txt"}
	_, err := lib.UpdateLocation(ctx, location)
	require.NoError(t, err)
	file := &File{Name: "saved.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
	require.NoError(t, lib.SaveFile(ctx, file))
	version := &FileVersion{FileID: file.ID, Signature: testSignature(t, make([]byte, 32), 7), Size: 7}
	require.NoError(t, db.Create(version).Error)
	media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ESTIMATE", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Position{MediaID: media.ID, Path: "stored.txt", Signature: version.Signature, HealthStatus: entity.PositionHealth_POSITION_HEALTH_DAMAGED, Size: 7}).Error)
	request := &entity.SelectionInspection{Restore: true, FileVersionIds: []int64{version.ID, version.ID},
		Destination: &entity.RestoreDestination{LocationId: location.ID, Path: "output"}}
	reply, err := lib.InspectSelection(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, reply.FileCount)
	require.EqualValues(t, 7, reply.TotalBytes)
	require.Zero(t, reply.UnknownSizeFileCount)
	require.EqualValues(t, 1, reply.MissingCopyCount)
	require.EqualValues(t, 1, reply.IgnoredOutputCount)
	require.Zero(t, reply.SeriesCopyCount)

	// The same copy on a Media series member is still missing, and Restore tries its series.
	require.NoError(t, db.Model(&Media{}).Where("id = ?", media.ID).Updates(map[string]any{"series_id": 1, "series_number": 1}).Error)
	reply, err = lib.InspectSelection(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, reply.MissingCopyCount)
	require.EqualValues(t, 1, reply.SeriesCopyCount)

	// Explicit salvage changes availability, never the expected size or Ignore result.
	request.AllowDamagedCopies = true
	reply, err = lib.InspectSelection(ctx, request)
	require.NoError(t, err)
	require.Zero(t, reply.MissingCopyCount)
	require.EqualValues(t, 7, reply.TotalBytes)
	require.EqualValues(t, 1, reply.IgnoredOutputCount)
}

func TestRestoreEstimateRejectsMissingIntegrityFacts(t *testing.T) {
	for _, scenario := range []string{"missing baseline", "negative size"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			db, lib := newTestLibrary(t)
			file := &File{Name: "saved.txt", Kind: entity.FileKind_FILE_KIND_REGULAR}
			require.NoError(t, lib.SaveFile(ctx, file))
			version := &FileVersion{FileID: file.ID, Signature: []byte{0, 255, 1}, Size: 7}
			if scenario == "missing baseline" {
				version.Signature = []byte{0}
			}
			if scenario == "negative size" {
				version.Size = -1
			}
			require.NoError(t, db.Create(version).Error)
			media, err := lib.CreateMedia(ctx, &Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ESTIMATE", Profile: entity.NewTapeProfile(nil, "")})
			require.NoError(t, err)
			copy := &Position{MediaID: media.ID, Path: "stored.txt", Signature: version.Signature, Size: version.Size}
			require.NoError(t, db.Create(copy).Error)
			for _, salvage := range []bool{false, true} {
				reply, err := lib.InspectSelection(ctx, &entity.SelectionInspection{Restore: true, FileVersionIds: []int64{version.ID}, AllowDamagedCopies: salvage})
				require.NoError(t, err)
				require.EqualValues(t, 1, reply.MissingCopyCount)
				require.EqualValues(t, 1, reply.FileCount)
			}
		})
	}
}
