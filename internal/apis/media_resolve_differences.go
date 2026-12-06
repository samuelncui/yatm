package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
)

func (s *mediaService) ResolveDifferences(ctx context.Context, req *entity.ResolveDifferencesRequest) (*entity.ResolveDifferencesResponse, error) {
	if req == nil || req.Id <= 0 {
		return nil, fmt.Errorf("%w: resolving Media differences needs a positive id", executor.ErrInvalidRequest)
	}
	if err := library.ValidateResolution(req.Changed, req.Vanished); err != nil {
		return nil, fmt.Errorf("%w: %w", executor.ErrInvalidRequest, err)
	}
	resolved, err := s.api.lib.ResolveDifferences(ctx, req.Id, req.Changed, req.Vanished)
	if err != nil {
		return nil, err
	}
	return &entity.ResolveDifferencesResponse{PositionCount: resolved}, nil
}
