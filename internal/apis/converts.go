package apis

import (
	"fmt"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"google.golang.org/protobuf/proto"
)

func convertPositions(positions ...*library.Position) []*entity.Position {
	// Persisted instants are already exact signed nanoseconds; no display-time conversion is needed.
	results := make([]*entity.Position, 0, len(positions))
	for _, p := range positions {
		sha256, _ := entity.SignatureSHA256(p.Signature)
		results = append(results, &entity.Position{
			Id:              p.ID,
			Signature:       p.Signature,
			MediaId:         p.MediaID,
			Path:            p.Path,
			Mode:            int64(p.Mode),
			MtimeNs:         p.MtimeNS,
			WrittenAtNs:     p.WrittenAtNS,
			SizeBytes:       p.Size,
			StoredSizeBytes: p.StoredSize,
			Sha256:          sha256,
			Health:          p.HealthStatus, CheckedAtNs: p.HealthDetail.GetCheckedAtNs(), HealthJobId: p.HealthDetail.GetJobId(),
		})
	}
	return results
}

func convertMedia(value *library.Media) (*entity.Media, error) {
	// The immutable profile remains the authority for supported Media operations.
	if value == nil {
		return nil, nil
	}
	capabilities, err := mediapkg.CapabilitiesForProfile(value.Profile)
	if err != nil {
		return nil, fmt.Errorf("convert Media capabilities failed, media_id=%d, %w", value.ID, err)
	}

	// The saved key never leaves the Library through the API; only its presence is reported.
	profile := proto.Clone(value.Profile).(*entity.MediaProfile)
	keySaved := false
	if tape := profile.GetTape(); tape != nil {
		keySaved, tape.EncryptionKey = tape.EncryptionKey != "", ""
	}

	// A member's series facts are reported as fields; its data object list stays in the Library. A Tape's
	// write records have a listing of their own.
	series := profile.GetSeries()
	profile.Series, profile.TapeWrites = nil, nil
	var seriesID, seriesNumber int64
	if value.SeriesID != nil && value.SeriesNumber != nil {
		seriesID, seriesNumber = *value.SeriesID, *value.SeriesNumber
	}
	return &entity.Media{
		Id: value.ID, Kind: value.Kind, Identity: value.Identity, Name: value.Name,
		Capabilities: capabilities.ToEntity(),
		Profile:      profile, CreatedAtNs: value.CreatedAtNS,
		EncryptionKeySaved: keySaved,
		CapacityBytes:      value.CapacityBytes,
		WrittenBytes:       value.WrittenBytes,
		SeriesId:           seriesID,
		SeriesNumber:       seriesNumber,
		WriteState:         series.GetWriteState(),
		Closing:            series.GetClosing(),
		Lost:               series.GetLost(),
	}, nil
}

func convertJobs(jobs ...*executor.Job) []*entity.Job {
	converted := make([]*entity.Job, 0, len(jobs))
	for _, job := range jobs {
		converted = append(converted, job.ToEntity())
	}
	return converted
}
