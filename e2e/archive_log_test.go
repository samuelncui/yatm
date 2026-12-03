//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func requireArchiveNoSpaceCheckpointLog(
	t *testing.T,
	ctx context.Context,
	client entity.JobServiceClient,
	jobID, mediaID, files, writtenBytes int64,
) {
	t.Helper()
	var checkpoint map[string]string
	scanner := bufio.NewScanner(strings.NewReader(jobLogText(t, client, jobID)))
	for scanner.Scan() {
		fields := parseLogFields(scanner.Text())
		if fields["event"] == "archive_media_checkpoint" {
			checkpoint = fields
		}
	}
	require.NoError(t, scanner.Err())
	require.Equal(t, "no_space", checkpoint["reason"])
	require.Equal(t, fmt.Sprint(mediaID), checkpoint["media_id"])
	require.Equal(t, fmt.Sprint(files), checkpoint["files"])
	require.Equal(t, fmt.Sprint(writtenBytes), checkpoint["bytes"])
	require.Contains(t, checkpoint, "error")
}

func parseLogFields(line string) map[string]string {
	result := make(map[string]string)
	for _, field := range strings.Fields(line) {
		key, value, found := strings.Cut(field, "=")
		if found {
			result[key] = strings.Trim(value, `"`)
		}
	}
	return result
}

// jobLogText reads a Job's whole log through its log lines, oldest first.
func jobLogText(t *testing.T, client entity.JobServiceClient, id int64) string {
	t.Helper()
	return readJobLog(t, func(cursor int64) (*entity.ListJobLogLinesResponse, error) {
		return client.ListLogLines(context.Background(), &entity.ListJobLogLinesRequest{
			Id: id, Cursor: &cursor, Direction: entity.JobLogDirection_JOB_LOG_DIRECTION_NEWER})
	})
}

// cliJobLogText reads the same log through `job log-lines`.
func cliJobLogText(t *testing.T, ctx context.Context, connection *cliConnection, id int64) string {
	t.Helper()
	return readJobLog(t, func(cursor int64) (*entity.ListJobLogLinesResponse, error) {
		page := new(entity.ListJobLogLinesResponse)
		cliResult(t, ctx, connection, page, "job", "log-lines", decimal(id), "--direction", "newer", "--cursor", decimal(cursor))
		return page, nil
	})
}

func readJobLog(t *testing.T, read func(cursor int64) (*entity.ListJobLogLinesResponse, error)) string {
	t.Helper()
	var text strings.Builder
	cursor := int64(0)
	for {
		page, err := read(cursor)
		require.NoError(t, err)
		for _, line := range page.Lines {
			text.WriteString(line.Text)
			if line.Complete {
				text.WriteByte('\n')
			}
		}
		if !page.HasNewer {
			return text.String()
		}
		require.Greater(t, page.AfterCursor, cursor, "the log cursor must advance")
		cursor = page.AfterCursor
	}
}
