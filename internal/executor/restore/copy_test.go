package restore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/files"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type copyResults struct {
	grpc.ServerStream
	summary *entity.FileOperationSummary
}

func (s *copyResults) Context() context.Context { return context.Background() }
func (s *copyResults) Send(result *entity.FileOperationResult) error {
	s.summary = result.Summary
	return nil
}

// restoreSelected restores one Library selection from the Volume into directory and returns the
// restored files' contents by their path below it.
func restoreSelected(t *testing.T, exe *executor.Executor, identity string, fileID int64, directory string) map[string]string {
	t.Helper()
	require.NoError(t, os.Mkdir(filepath.Join(exe.Paths().Target, directory), 0o755))
	ctx := context.Background()
	reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateRestoreJobRequest{Spec: &entity.RestoreJobSpec{
		Destination: &entity.RestoreDestination{LocationId: 1, Path: directory},
		Selections: []*entity.FileSelection{{Target: &entity.FileSelection_Library{Library: &entity.LibrarySelection{FileId: fileID}},
			Scope: entity.FileScope_FILE_SCOPE_ALL}},
	}})
	require.NoError(t, err)
	waitIndexed(t, exe, reply.Job.Id)
	value, err := exe.GetJobRunner(ctx, reply.Job.Id)
	require.NoError(t, err)
	runner := value.(*jobRestoreRunner)
	_, err = (&service{exe: exe}).RestoreMedia(ctx, &entity.RestoreMediaRequest{Id: reply.Job.Id, Target: readVolumeTarget(exe, identity)})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		record := new(executor.JobRecord)
		err := runner.db.First(record, 1).Error
		return err == nil && record.Status == entity.JobStatus_JOB_STATUS_COMPLETED && !exe.IsRunning(reply.Job.Id)
	}, 30*time.Second, 10*time.Millisecond)

	var copies []*Copy
	require.NoError(t, runner.db.Order("id").Find(&copies).Error)
	restored := make(map[string]string, len(copies))
	for _, item := range copies {
		target := loadTestCopyCandidate(t, runner, item).TargetPath
		content, err := os.ReadFile(runner.restoreTarget(target))
		require.NoError(t, err)
		restored[target] = string(content)
	}
	return restored
}

func TestCopiedFileRestoresFromTheSameArchivedCopy(t *testing.T) {
	// One file is archived on a Volume.
	exe, lib := setupTestExecutor(t)
	ctx := context.Background()
	_, identity, root := volumesOf(exe).Add(t, "fixture", false)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "batch"), 0o755))
	content := "restored through a copy"
	require.NoError(t, os.WriteFile(filepath.Join(root, "batch", "file.txt"), []byte(content), 0o644))
	media, source := createMediaFile(t, lib, &library.Media{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: identity, Name: "fixture",
		Profile: entity.NewVolumeProfile("SN", false), CreatedAtNS: time.Now().UnixNano(),
	}, "batch", "batch/file.txt", []byte(content), nil)
	folder, err := lib.MkdirAll(ctx, 0, "holds", 0o755)
	require.NoError(t, err)
	source.ParentID = folder.ID
	require.NoError(t, lib.SaveFile(ctx, source))
	other, err := lib.MkdirAll(ctx, 0, "holds/other", 0o755)
	require.NoError(t, err)

	// Copying it needs neither the disk nor the original, and reads and writes nothing on them.
	mounted := filepath.Join(root, "batch", "file.txt")
	require.NoError(t, os.Chmod(mounted, 0o000))
	before, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 1000)
	require.NoError(t, err)
	stream := new(copyResults)
	require.NoError(t, files.Copy(exe, &entity.CopyFilesRequest{
		Sources:     []*entity.FileOperationRef{{Target: &entity.FileOperationRef_FileId{FileId: source.ID}}},
		Destination: &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: other.ID}},
	}, stream))
	require.EqualValues(t, 1, stream.summary.SucceededCount)
	after, _, err := lib.ListPositionsPage(ctx, media.ID, "", "", 1000)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.NoError(t, os.Chmod(mounted, 0o644))
	copied, err := lib.GetByPath(ctx, other.ID, "file.txt")
	require.NoError(t, err)
	require.NotNil(t, copied)
	facts, err := lib.ReadFileFacts(ctx, []int64{copied.ID}, true, true)
	require.NoError(t, err)
	require.Nil(t, facts[copied.ID].Original)

	// The copy restores alone, and a folder holding both writes both.
	require.Equal(t, map[string]string{"holds/other/file.txt": content}, restoreSelected(t, exe, identity, copied.ID, "alone"))
	require.Equal(t, map[string]string{"holds/file.txt": content, "holds/other/file.txt": content},
		restoreSelected(t, exe, identity, folder.ID, "folder"))
}
