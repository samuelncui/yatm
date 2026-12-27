package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
)

func (s *mediaService) ListTapeWrites(ctx context.Context, req *entity.ListTapeWritesRequest) (*entity.ListTapeWritesResponse, error) {
	if req.Limit != nil && *req.Limit == 0 {
		return nil, fmt.Errorf("%w: a Tape write limit must be positive", executor.ErrInvalidRequest)
	}

	writes, hasMore, err := s.api.lib.ListTapeWrites(ctx, req.Id, req.GetLimit(), req.GetOffset())
	if err != nil {
		return nil, fmt.Errorf("list Tape writes failed, %w", err)
	}
	reports := make([]*entity.TapeWriteReport, 0, len(writes))
	for _, write := range writes {
		verdict := library.JudgeTapeWrite(write)
		reports = append(reports, &entity.TapeWriteReport{
			Write: write, RewrittenPercent: verdict.RewrittenPercent, ExtraCapacityPercent: verdict.ExtraCapacityPercent,
			Quality: verdict.Quality, Alerts: tape.AlertNames(write.GetAlertFlags()),
		})
	}
	return &entity.ListTapeWritesResponse{Reports: reports, HasMore: hasMore}, nil
}
