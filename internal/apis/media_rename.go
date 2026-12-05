package apis

import (
	"context"
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

func (s *mediaService) Rename(ctx context.Context, req *entity.RenameMediaRequest) (*entity.RenameMediaResponse, error) {
	if req == nil || req.Id <= 0 {
		return nil, fmt.Errorf("%w: Media rename needs a positive id", executor.ErrInvalidRequest)
	}
	stored, err := s.api.lib.RenameMedia(ctx, req.Id, req.Name)
	if err != nil {
		return nil, err
	}

	media, err := convertMedia(stored)
	if err != nil {
		return nil, err
	}
	return &entity.RenameMediaResponse{Media: media}, nil
}
