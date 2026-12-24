package archive

import (
	"context"

	"github.com/samuelncui/yatm/entity"
)

func (s *service) GetCreation(
	ctx context.Context, req *entity.GetArchiveJobCreationRequest,
) (*entity.GetArchiveJobCreationResponse, error) {
	// Read stored inputs without opening the runner or touching its manifest and Preview Job.
	id, err := s.exe.CreationJobID(ctx, entity.JobKind_JOB_KIND_ARCHIVE, req.GetId(), req.GetLatest())
	if err != nil || req.GetLatest() && id == 0 {
		return &entity.GetArchiveJobCreationResponse{}, err
	}
	var config Config
	priority, err := s.exe.ReadJobConfig(ctx, id, entity.JobKind_JOB_KIND_ARCHIVE, &config)
	if err != nil {
		return nil, err
	}

	// The latest Archive is the last one with files: closing a Media series has no options to start from.
	for req.GetLatest() && config.Spec.CloseSeriesId != nil {
		if id, err = s.exe.LatestJobID(ctx, entity.JobKind_JOB_KIND_ARCHIVE, id); err != nil || id == 0 {
			return &entity.GetArchiveJobCreationResponse{}, err
		}
		config = Config{}
		if priority, err = s.exe.ReadJobConfig(ctx, id, entity.JobKind_JOB_KIND_ARCHIVE, &config); err != nil {
			return nil, err
		}
	}

	// Preview is stored as the effective companion Scan policy, not a second Create payload.
	request := &entity.CreateArchiveJobRequest{Priority: priority, Spec: config.Spec}
	if preview := config.CompanionPreview.GetSpec(); preview != nil {
		request.PreviewPolicy = preview.PreviewPolicy
		request.ForceRehash = config.CompanionPreview.GetSpec().GetSignaturePolicy() == entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ
	} else if len(config.Spec.GetSelections()) > 0 || config.Spec.GetCloseSeriesId() != 0 {
		request.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_NONE
	}
	reply := &entity.GetArchiveJobCreationResponse{Request: request}
	if len(config.Spec.GetSelections()) == 0 && config.Spec.GetCloseSeriesId() == 0 {
		reply.UnavailableReason = "The original Archive selections are unavailable. " +
			"Imported v0.1.x Jobs do not retain their public creation inputs; select files and review the options."
	}
	return reply, nil
}
