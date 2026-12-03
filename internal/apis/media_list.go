package apis

import (
	"context"
	"fmt"
	"sort"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/tools"
)

func (s *mediaService) List(ctx context.Context, req *entity.ListMediaRequest) (*entity.ListMediaResponse, error) {
	// Reject an absent request before routing its typed filter.
	if req == nil {
		return nil, fmt.Errorf("%w: Media list request is missing", executor.ErrInvalidRequest)
	}

	// Resolve the requested Library page through the existing typed oneof router.
	var values []*library.Media
	var hasMore bool
	route := tools.NewActionRouter[*entity.ListMediaRequest, entity.OneofListMediaRequest](
		tools.ActionMethod(func(ctx context.Context, filter *entity.MediaFilter) error {
			var err error
			values, hasMore, err = s.api.lib.ListMediaPage(ctx, filter)
			return err
		}),
		tools.ActionMethod(func(ctx context.Context, filter *entity.MediaIds) error {
			indexed, err := s.api.lib.MGetMedia(ctx, filter.Ids...)
			if err != nil {
				return err
			}
			values = make([]*library.Media, 0, len(indexed))
			for _, value := range indexed {
				values = append(values, value)
			}
			sort.Slice(values, func(i, j int) bool { return values[i].ID < values[j].ID })
			return nil
		}),
	)
	if err := route(ctx, req); err != nil {
		return nil, err
	}

	// Convert durable Media facts.
	result := make([]*entity.Media, 0, len(values))
	for _, value := range values {
		converted, err := convertMedia(value)
		if err != nil {
			return nil, err
		}
		result = append(result, converted)
	}
	return &entity.ListMediaResponse{Media: result, HasMore: hasMore}, nil
}
