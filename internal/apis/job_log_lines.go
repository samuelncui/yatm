package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

func (api *API) ListLogLines(ctx context.Context, req *entity.ListJobLogLinesRequest) (*entity.ListJobLogLinesResponse, error) {
	if req.Cursor != nil && *req.Cursor < 0 {
		return nil, fmt.Errorf("%w: log cursor must not be negative, cursor=%d", executor.ErrInvalidRequest, *req.Cursor)
	}
	if req.Direction != entity.JobLogDirection_JOB_LOG_DIRECTION_OLDER && req.Direction != entity.JobLogDirection_JOB_LOG_DIRECTION_NEWER {
		return nil, fmt.Errorf("%w: invalid log direction, direction=%s", executor.ErrInvalidRequest, req.Direction)
	}

	page, err := api.exe.ListLogLines(ctx, req.Id, executor.JobLogQuery{
		Cursor: req.Cursor,
		Older:  req.Direction == entity.JobLogDirection_JOB_LOG_DIRECTION_OLDER,
		Level:  req.Level,
		Query:  req.Query,
	})
	if err != nil {
		return nil, err
	}

	lines := make([]*entity.JobLogLine, 0, len(page.Lines))
	for _, line := range page.Lines {
		lines = append(lines, &entity.JobLogLine{
			Offset: line.Offset, EndOffset: line.EndOffset, Text: line.Text, Level: line.Level,
			Continuation: line.Continuation, Complete: line.Complete,
		})
	}
	return &entity.ListJobLogLinesResponse{
		Lines: lines, BeforeCursor: page.BeforeCursor, AfterCursor: page.AfterCursor, HasOlder: page.HasOlder, HasNewer: page.HasNewer,
	}, nil
}
