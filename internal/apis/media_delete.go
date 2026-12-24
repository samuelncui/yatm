package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

func (s *mediaService) Delete(ctx context.Context, req *entity.DeleteMediaRequest) (*entity.DeleteMediaResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: Media delete request is missing", executor.ErrInvalidRequest)
	}

	// Deleting every member of a series removes its scratch files before its records, so a failed
	// removal leaves the members for a repeated deletion.
	if !req.Dryrun {
		series, err := s.api.lib.WhollySelectedSeries(ctx, req.Ids...)
		if err != nil {
			return nil, err
		}
		for _, id := range series {
			if err := s.api.exe.RemoveSeriesScratch(ctx, id); err != nil {
				return nil, err
			}
		}
	}

	// Delete the records; other selected series members are kept and marked lost.
	result, err := s.api.lib.DeleteMedia(ctx, req.Dryrun, req.Ids...)
	if err != nil {
		return nil, err
	}
	return &entity.DeleteMediaResponse{MediaCount: result.Media, PositionCount: result.Positions, LostMediaCount: result.Lost}, nil
}
