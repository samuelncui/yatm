package apis

import (
	"context"
	"fmt"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
)

func (s *mediaService) Inspect(ctx context.Context, req *entity.InspectMediaRequest) (*entity.InspectMediaResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: inspect Media request is missing", executor.ErrInvalidRequest)
	}

	// Inspect the physical target; the executor holds the device lease only while it identifies.
	device := strings.TrimSpace(req.Device)
	identified, recommended, signatures, err := s.api.exe.InspectMedia(ctx, req.Kind, device)
	if err != nil {
		return nil, err
	}
	identity := identified.Identity
	if identity == "" && req.Kind == entity.MediaKind_MEDIA_KIND_TAPE && req.Identity != nil {
		identity, err = entity.NormalizeTapeBarcode(*req.Identity)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid inspected Tape identity, %w", executor.ErrInvalidRequest, err)
		}
	}

	// A request carries no profile, so a Tape is described through an LTFS profile that stands in for its
	// unknown format; the choice is harmless because Tape capabilities do not depend on the format.
	var given *entity.MediaProfile
	if req.Kind == entity.MediaKind_MEDIA_KIND_TAPE {
		given = entity.NewTapeProfile(nil, "")
	}
	profile, err := s.api.exe.DescribeUnrecordedMedia(req.Kind, identified, given)
	if err != nil {
		return nil, err
	}

	// Only a Volume's inspection lists signatures.
	listed := make([]*entity.DiskSignature, 0, len(signatures))
	for _, signature := range signatures {
		listed = append(listed, &entity.DiskSignature{Type: signature.Type, Uuid: signature.UUID, Label: signature.Label, Offset: signature.Offset})
	}
	kind := req.Kind

	// Return physical identity even when the Media has not been registered in the Library.
	reply := &entity.InspectMediaResponse{Identity: identity, Profile: profile, RecommendedScriptGroup: recommended, Signatures: listed}
	if identity == "" {
		return reply, nil
	}
	stored, err := s.api.lib.GetMediaByIdentity(ctx, kind, identity)
	if err != nil {
		return nil, fmt.Errorf("inspect Library Media failed, identity=%q, %w", identity, err)
	}
	if stored == nil {
		return reply, nil
	}

	// The identity alone selects the record; Library statistics follow it.
	stats, err := s.api.lib.GetMediaStats(ctx, stored.ID)
	if err != nil {
		return nil, fmt.Errorf("inspect Library Media statistics failed, identity=%q, %w", identity, err)
	}
	reply.Media, err = convertMedia(stored)
	if err != nil {
		return nil, err
	}
	reply.FileCount = stats.FileCount
	reply.LastWrittenAtNs = stats.LastWrittenAtNS
	return reply, nil
}
