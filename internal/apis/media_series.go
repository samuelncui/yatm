package apis

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// minSeriesShardBytes is the smallest shard size a series is created with.
const minSeriesShardBytes = 1 << 20

func (s *mediaService) CreateSeries(ctx context.Context, req *entity.CreateSeriesRequest) (*entity.CreateSeriesResponse, error) {
	// The Library checks the name, k and m; the capacity only sizes the shards.
	if req == nil || req.CapacityBytes <= 0 {
		return nil, fmt.Errorf("%w: a Media series needs a positive estimated capacity", executor.ErrInvalidRequest)
	}

	// A new series always uses the one supported code.
	k, m := int(req.K), int(req.M)
	series, err := s.api.lib.CreateSeries(ctx, &library.MediaSeries{
		Name: req.Name,
		StoredParams: &entity.SeriesParams{
			K: req.K, M: req.M, ShardSizeBytes: max(parity.ShardSizeFor(req.CapacityBytes, k, m), minSeriesShardBytes),
			Code: entity.SeriesCode_SERIES_CODE_CAUCHY_REED_SOLOMON_GF256,
		},
	})
	if err != nil {
		return nil, err
	}
	return &entity.CreateSeriesResponse{Series: series.ToEntity()}, nil
}

func (s *mediaService) ListSeries(ctx context.Context, req *entity.ListSeriesRequest) (*entity.ListSeriesResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: Media series list request is missing", executor.ErrInvalidRequest)
	}
	rows, hasMore, err := s.api.lib.ListSeriesPage(ctx, req.Query, req.OpenOnly, req.Limit, req.BeforeId)
	if err != nil {
		return nil, err
	}
	series := make([]*entity.MediaSeries, 0, len(rows))
	for _, row := range rows {
		series = append(series, row.ToEntity())
	}
	return &entity.ListSeriesResponse{Series: series, HasMore: hasMore}, nil
}

func (s *mediaService) InspectSeries(ctx context.Context, req *entity.InspectSeriesRequest) (*entity.InspectSeriesResponse, error) {
	// Read the series with its members and the parity shards recorded for it.
	if req == nil || req.Id <= 0 {
		return nil, fmt.Errorf("%w: Media series inspection needs a positive id", executor.ErrInvalidRequest)
	}
	series, err := s.api.lib.GetSeries(ctx, req.Id)
	if err != nil {
		return nil, err
	}
	members, err := s.api.lib.ListSeriesMembers(ctx, series.ID)
	if err != nil {
		return nil, err
	}
	shards, err := s.api.lib.ListParityShards(ctx, library.ParityShardFilter{SeriesID: series.ID})
	if err != nil {
		return nil, err
	}

	// Count each parity group's shards on Media that are not lost, and each Media's unhealthy ones.
	lost := make(map[int64]struct{})
	for _, member := range members {
		if member.Profile.GetSeries().GetLost() {
			lost[member.ID] = struct{}{}
		}
	}
	onMedia, unhealthy := make(map[int64]uint32), make(map[int64]uint32)
	for _, shard := range shards {
		if _, ok := lost[shard.MediaID]; !ok {
			onMedia[shard.GroupNumber]++
		}
		if shard.HealthStatus != entity.PositionHealth_POSITION_HEALTH_HEALTHY {
			unhealthy[shard.MediaID]++
		}
	}

	// Each member reports the weakest parity group among those of its data shards that hold data.
	response := &entity.InspectSeriesResponse{Series: series.ToEntity(), Members: make([]*entity.SeriesMember, 0, len(members))}
	for _, member := range members {
		media, err := convertMedia(member)
		if err != nil {
			return nil, err
		}
		var onMediaMin *uint32
		for _, shard := range member.Profile.GetSeries().GetDataShards() {
			if shard.ValidLengthBytes == 0 {
				continue
			}
			if count := onMedia[shard.Group]; onMediaMin == nil || count < *onMediaMin {
				onMediaMin = &count
			}
		}
		response.Members = append(response.Members, &entity.SeriesMember{Media: media, ParityOnMedia: onMediaMin, UnhealthyParityShardCount: unhealthy[member.ID]})
	}

	// Report the series' scratch use where its scratch directories are configured and can be read.
	dataDirectory, parityDirectory := s.api.exe.SeriesScratch(series.ID)
	response.DataShardScratchBytes = scratchBytes(ctx, dataDirectory)
	response.ParityShardScratchBytes = scratchBytes(ctx, parityDirectory)

	// Report the running computation of parity shards, or the last one when it failed.
	progress, failure := s.api.exe.SeriesComputation(series.ID)
	if progress == nil {
		return response, nil
	}
	response.Computation = &entity.SeriesComputation{Group: int64(progress.Group), DoneBytes: progress.DoneBytes, TotalBytes: progress.TotalBytes}
	if failure != nil {
		response.Computation.Error = usertext.Describe(failure)
	}
	if progress.Remaining > 0 {
		response.Computation.RemainingMs = proto.Int64(progress.Remaining.Milliseconds())
	}
	return response, nil
}

func (s *mediaService) DeleteSeries(ctx context.Context, req *entity.DeleteSeriesRequest) (*entity.DeleteSeriesResponse, error) {
	if req == nil || req.Id <= 0 {
		return nil, fmt.Errorf("%w: Media series deletion needs a positive id", executor.ErrInvalidRequest)
	}
	if err := s.api.lib.DeleteSeries(ctx, req.Id, func(id int64) error { return s.api.exe.RemoveSeriesScratch(ctx, id) }); err != nil {
		return nil, err
	}
	return &entity.DeleteSeriesResponse{}, nil
}

// scratchBytes adds the sizes of the regular files under directory: zero when the directory does not exist,
// and absent for an empty directory name or a directory that cannot be read, so that a failing scratch disk
// does not hide the series.
func scratchBytes(ctx context.Context, directory string) *int64 {
	if directory == "" {
		return nil
	}
	var total int64
	if err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		// A computation renames and removes files meanwhile.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	}); err != nil {
		logrus.WithContext(ctx).WithError(err).Warnf("measure Media series scratch failed, path=%q", directory)
		return nil
	}
	return &total
}
