package archive

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func publishArchiveOriginal(t *testing.T, exe *executor.Executor, name string, content []byte) (*library.Location, *library.File, string) {
	// Publish a real ordinary file with the same observed facts as a successful Analyze.
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(exe.Paths().Source, name)
	require.NoError(t, os.Mkdir(root, 0755))
	root, err := exe.LocationRoot(root)
	require.NoError(t, err)
	filename := filepath.Join(root, "original.txt")
	require.NoError(t, os.WriteFile(filename, content, 0644))
	info, err := os.Stat(filename)
	require.NoError(t, err)
	source := &library.Location{Name: name, RootPath: root, ExecutorID: "local"}
	require.NoError(t, exe.Lib().CreateLocation(ctx, source))
	hash := sha256.Sum256(content)
	source, err = exe.Lib().PublishAnalyzed(ctx, source.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		return yield(&library.ObservedEntry{Path: "original.txt", Size: info.Size(), Mode: uint32(info.Mode()), MtimeNS: info.ModTime().UnixNano(),
			Signature: testSignature(hash[:], info.Size())})
	}, nil, nil)
	require.NoError(t, err)
	rows, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 10)
	require.NoError(t, err)
	file, err := exe.Lib().GetFile(ctx, rows[0].FileID)
	require.NoError(t, err)
	return source, file, filename
}

func TestLibraryArchiveFreezesIdentityAndFollowsOnlyItsOriginal(t *testing.T) {
	// Independent originals never become substitute sources merely because their content matches.
	exe := setupTestExecutor(t, executor.Scripts{})
	ctx := context.Background()
	content := []byte("stable original")
	source, file, first := publishArchiveOriginal(t, exe, "first", content)
	_, duplicate, second := publishArchiveOriginal(t, exe, "second", content)
	require.NotEqual(t, file.ID, duplicate.ID)
	file.Note = "Keep this organization"
	require.NoError(t, exe.Lib().SaveFile(ctx, file))
	source, err := exe.Lib().PublishAnalyzed(ctx, source.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		return yield(&library.ObservedEntry{FileID: file.ID, Path: "original.txt", Size: file.Size, Mode: file.Mode, MtimeNS: file.ModTime.UnixNano(), Signature: file.Signature})
	}, nil, nil)
	require.NoError(t, err)
	created, err := (&service{exe: exe}).Create(ctx, &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{Selections: archiveSelections(file.ParentID, file.ID, file.ID)}})
	require.NoError(t, err)
	waitIndexed(t, exe, created.Job.Id)
	value, err := exe.GetJobRunner(ctx, created.Job.Id)
	require.NoError(t, err)
	r := value.(*jobArchiveRunner)
	var items []*Item
	require.NoError(t, r.db.Find(&items).Error)
	require.Len(t, items, 1)
	item := items[0]
	frozen := item.TargetPath
	require.Equal(t, file.Signature, item.Data.Signature)

	// A logical rename leaves the frozen target unchanged; an unavailable original cannot borrow the duplicate.
	file.Name = "renamed-logically.txt"
	require.NoError(t, exe.Lib().SaveFile(ctx, file))
	require.NoError(t, os.Rename(first, first+"-unavailable"))
	uuid, _ := newTestVolume(t, exe, "archive")
	volumeRoot := volumesOf(exe).Dir(uuid)
	_, err = (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: created.Job.Id, Target: volumeTarget(exe, uuid)})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(created.Job.Id) }, 15*time.Second, 10*time.Millisecond)
	require.NoError(t, r.db.First(item, item.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_PENDING, item.Status)
	require.NotEqual(t, second, item.Data.SourcePath)
	// A retry can follow the same File to another Location without losing either source's history.
	movedRoot := filepath.Join(exe.Paths().Source, "relocated")
	require.NoError(t, os.Mkdir(movedRoot, 0755))
	movedRoot, err = exe.LocationRoot(movedRoot)
	require.NoError(t, err)
	movedPath := filepath.Join(movedRoot, "relocated.txt")
	require.NoError(t, os.Rename(first+"-unavailable", movedPath))
	source, err = exe.Lib().GetLocation(ctx, source.ID)
	require.NoError(t, err)
	// The source is unavailable: its complete observation contains nothing, so every recorded
	// original is retired (the absent manifest a Scan publishes for REMOVED rows).
	retired, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 100)
	require.NoError(t, err)
	_, err = exe.Lib().PublishAnalyzed(ctx, source.ID,
		func(context.Context, func(*library.ObservedEntry) error) error { return nil },
		func(_ context.Context, yield func(*library.ObservedEntry) error) error {
			for _, row := range retired {
				if err := yield(&library.ObservedEntry{FileID: row.FileID, Path: row.Path}); err != nil {
					return err
				}
			}
			return nil
		}, nil)
	require.NoError(t, err)
	relocated := &library.Location{Name: "Relocated", RootPath: movedRoot, ExecutorID: "local"}
	require.NoError(t, exe.Lib().CreateLocation(ctx, relocated))
	moved, err := os.Stat(movedPath)
	require.NoError(t, err)
	_, err = exe.Lib().PublishAnalyzed(ctx, relocated.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		return yield(&library.ObservedEntry{FileID: file.ID, Path: "relocated.txt", Size: moved.Size(), Mode: uint32(moved.Mode()), MtimeNS: moved.ModTime().UnixNano(), Signature: file.Signature})
	}, nil, nil)
	require.NoError(t, err)
	_, err = (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: created.Job.Id, Target: volumeTarget(exe, uuid)})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(created.Job.Id) }, 15*time.Second, 10*time.Millisecond)
	require.NoError(t, r.db.First(item, item.ID).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status)
	require.Equal(t, movedPath, item.Data.SourcePath)
	require.Equal(t, source.ID, item.Data.OriginalLocationId)
	require.Equal(t, frozen, item.TargetPath)
	actual, err := os.ReadFile(filepath.Join(volumeRoot, item.MediaPath))
	require.NoError(t, err)
	require.Equal(t, content, actual)

	// Publication binds the frozen File directly, without constructing another v1 File identity.
	positions, err := exe.Lib().ListMediaFilePositions(ctx, *item.MediaID, "", 100)
	require.NoError(t, err)
	require.Len(t, positions, 1)
	require.Equal(t, file.Signature, positions[0].Signature)
	versions, _, err := exe.Lib().ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	require.Equal(t, file.Signature, versions[0].Signature)
	otherVersions, _, err := exe.Lib().ListFileVersions(ctx, duplicate.ID, 0, 10)
	require.NoError(t, err)
	// Equal content is covered for the duplicate by the same copy; the copy is not its source.
	require.Len(t, otherVersions, 1)
	kept, err := exe.Lib().GetFile(ctx, file.ID)
	require.NoError(t, err)
	require.Equal(t, file.Signature, kept.Signature)
	require.Equal(t, file.Note, kept.Note)
}

func TestLibraryArchivePublishesActualTransferredContent(t *testing.T) {
	// The transfer result owns the archived facts; there is no second source-stability policy.
	exe := setupTestExecutor(t, executor.Scripts{})
	ctx := context.Background()
	_, file, filename := publishArchiveOriginal(t, exe, "source", []byte("before"))
	created, err := (&service{exe: exe}).Create(ctx, &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{Selections: archiveSelections(file.ID)}})
	require.NoError(t, err)
	waitIndexed(t, exe, created.Job.Id)
	info, err := os.Stat(filename)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, []byte("after!"), 0644))
	require.NoError(t, os.Chtimes(filename, info.ModTime(), info.ModTime()))
	uuid, _ := newTestVolume(t, exe, "archive")
	_, err = (&service{exe: exe}).WriteMedia(ctx, &entity.WriteArchiveMediaRequest{Id: created.Job.Id, Target: volumeTarget(exe, uuid)})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !exe.IsRunning(created.Job.Id) }, 15*time.Second, 10*time.Millisecond)

	// Publication records the bytes the engine actually transferred for the selected File.
	value, err := exe.GetJobRunner(ctx, created.Job.Id)
	require.NoError(t, err)
	var item Item
	require.NoError(t, value.(*jobArchiveRunner).db.First(&item).Error)
	require.Equal(t, entity.CopyStatus_COPY_STATUS_SUBMITTED, item.Status)
	require.NotEmpty(t, item.MediaPath)
	versions, _, err := exe.Lib().ListFileVersions(ctx, file.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, versions, 1)
	actual := sha256.Sum256([]byte("after!"))
	require.Equal(t, actual[:], positionHash(versions[0].Signature))
	require.Equal(t, int64(len("after!")), versions[0].Size)
}

func TestArchiveCapacityRefusalStillRecordsRelocatedLocation(t *testing.T) {
	// A file that the Media refuses still gets its outcome from the Location that holds its original now.
	exe := setupTestExecutor(t, executor.Scripts{})
	ctx := context.Background()
	content := []byte("relocated before refusal")
	source, file, first := publishArchiveOriginal(t, exe, "first", content)
	created, err := (&service{exe: exe}).Create(ctx, &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{Selections: archiveSelections(file.ParentID, file.ID)}})
	require.NoError(t, err)
	waitIndexed(t, exe, created.Job.Id)

	// Move the original to another Location before the Media attempt.
	movedRoot := filepath.Join(exe.Paths().Source, "relocated")
	require.NoError(t, os.Mkdir(movedRoot, 0755))
	movedRoot, err = exe.LocationRoot(movedRoot)
	require.NoError(t, err)
	require.NoError(t, os.Rename(first, filepath.Join(movedRoot, "relocated.txt")))
	retired, err := exe.Lib().LocationOriginalsPage(ctx, source.ID, nil, 100)
	require.NoError(t, err)
	_, err = exe.Lib().PublishAnalyzed(ctx, source.ID,
		func(context.Context, func(*library.ObservedEntry) error) error { return nil },
		func(_ context.Context, yield func(*library.ObservedEntry) error) error {
			for _, row := range retired {
				if err := yield(&library.ObservedEntry{FileID: row.FileID, Path: row.Path}); err != nil {
					return err
				}
			}
			return nil
		}, nil)
	require.NoError(t, err)
	relocated := &library.Location{Name: "Relocated", RootPath: movedRoot, ExecutorID: "local"}
	require.NoError(t, exe.Lib().CreateLocation(ctx, relocated))
	moved, err := os.Stat(filepath.Join(movedRoot, "relocated.txt"))
	require.NoError(t, err)
	_, err = exe.Lib().PublishAnalyzed(ctx, relocated.ID, func(_ context.Context, yield func(*library.ObservedEntry) error) error {
		return yield(&library.ObservedEntry{FileID: file.ID, Path: "relocated.txt", Size: moved.Size(), Mode: uint32(moved.Mode()), MtimeNS: moved.ModTime().UnixNano(), Signature: file.Signature})
	}, nil, nil)
	require.NoError(t, err)

	value, err := exe.GetJobRunner(ctx, created.Job.Id)
	require.NoError(t, err)
	var refused []*copyItem
	report := func(results []transfer.Result) error {
		for _, result := range results {
			refused = append(refused, result.Job.(*copyItem))
		}
		return nil
	}
	items, err := (&copySource{failures: new(mediapkg.ReadFailures), runner: value.(*jobArchiveRunner), session: capacityBoundarySession{}, reservations: new(mediapkg.Reservations), pageSize: batchSize, report: report}).nextPage(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.Empty(t, items)
	require.Len(t, refused, 1)
	require.ErrorIs(t, refused[0].preparedErr, mediapkg.ErrTargetNoSpace)
	require.Equal(t, filepath.Join(movedRoot, "relocated.txt"), refused[0].Source())
}
