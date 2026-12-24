package archive

import (
	"context"
	"fmt"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestArchivePagedReadsDoNotSort(t *testing.T) {
	ctx := context.Background()
	exe := setupTestExecutorWithPreviewer(t, executor.Scripts{}, archivePreviewer{})
	var files []int64
	for index := range 3 {
		_, file, _ := publishArchiveOriginal(t, exe, fmt.Sprintf("paged-%d", index), fmt.Appendf(nil, "content %d", index))
		files = append(files, file.ID)
	}
	reply, err := (&service{exe: exe}).Create(ctx, &entity.CreateArchiveJobRequest{Spec: &entity.ArchiveJobSpec{Selections: archiveSelections(files...)}})
	require.NoError(t, err)
	waitIndexed(t, exe, reply.Job.Id)
	runner, err := exe.GetJobRunner(ctx, reply.Job.Id)
	require.NoError(t, err)
	resourcetest.CheckPagedReads(t, runner.(*jobArchiveRunner).db)
	archiveToVolume(t, exe, reply.Job.Id)
}
