package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
)

const maxMediaPositionPageSize = 1000

func (s *mediaService) ListPositions(ctx context.Context, req *entity.ListMediaPositionsRequest) (*entity.ListMediaPositionsResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: Media positions request is missing", executor.ErrInvalidRequest)
	}
	limit := int(req.GetLimit())
	if limit == 0 {
		limit = 200
	}
	if limit < 0 || limit > maxMediaPositionPageSize {
		return nil, fmt.Errorf("%w: Media position page limit is invalid, limit=%d", executor.ErrInvalidRequest, limit)
	}
	if len(req.Health) > 0 && req.Directory != "" {
		return nil, fmt.Errorf("%w: a health filter lists the whole Media and takes no directory", executor.ErrInvalidRequest)
	}
	for _, health := range req.Health {
		if _, known := entity.PositionHealth_name[int32(health)]; !known || health == entity.PositionHealth_POSITION_HEALTH_UNSPECIFIED {
			return nil, fmt.Errorf("%w: unknown Position health %d", executor.ErrInvalidRequest, health)
		}
	}

	// Page immediate children, or the file copies of the asked health, by the stable physical path cursor.
	var positions []*library.Position
	var hasMore bool
	var err error
	if len(req.Health) > 0 {
		positions, hasMore, err = s.api.lib.ListMediaPositionsByHealth(ctx, req.Id, req.Health, req.GetAfterPath(), limit)
	} else {
		positions, hasMore, err = s.api.lib.ListPositionsPage(ctx, req.Id, req.Directory, req.GetAfterPath(), limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list Media positions failed, %w", err)
	}
	return &entity.ListMediaPositionsResponse{Positions: convertPositions(positions...), HasMore: hasMore}, nil
}
