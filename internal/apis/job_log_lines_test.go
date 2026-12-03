package apis

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

func TestListLogLinesMapsExecutorPage(t *testing.T) {
	// The handler validates the request shape and maps the executor page onto the response.
	work := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(work, "jobs", "1"), 0o755))
	content := "level=info msg=first\nlevel=error msg=second\nlevel=error msg=partial"
	require.NoError(t, os.WriteFile(filepath.Join(work, "jobs", "1", "job.log"), []byte(content), 0o644))
	api := New(nil, executor.New(nil, nil, nil, nil, executor.Paths{Work: work}, executor.Scripts{}, nil), nil)

	reply, err := api.ListLogLines(t.Context(), &entity.ListJobLogLinesRequest{
		Id: 1, Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_OLDER, Level: "error",
	})
	require.NoError(t, err)
	require.Len(t, reply.Lines, 2)
	require.Equal(t, &entity.JobLogLine{
		Offset: 21, EndOffset: 44, Text: "level=error msg=second", Level: "error", Complete: true,
	}, reply.Lines[0])
	require.False(t, reply.Lines[1].Complete)
	require.Equal(t, int64(0), reply.BeforeCursor)
	require.Equal(t, int64(len(content)), reply.AfterCursor)
	require.False(t, reply.HasOlder)
	require.False(t, reply.HasNewer)

	missing, err := api.ListLogLines(t.Context(), &entity.ListJobLogLinesRequest{Id: 2, Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_NEWER})
	require.NoError(t, err)
	require.Empty(t, missing.Lines)

	negative := int64(-1)
	for _, req := range []*entity.ListJobLogLinesRequest{
		{Id: 1, Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_OLDER, Cursor: &negative},
		{Id: 1},
		{Id: 1, Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_OLDER, Level: "loud"},
	} {
		_, err = api.ListLogLines(t.Context(), req)
		require.ErrorIs(t, err, executor.ErrInvalidRequest)
	}
}
