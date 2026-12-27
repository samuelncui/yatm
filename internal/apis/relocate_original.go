package apis

import (
	"context"
	"errors"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/usertext"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *filesService) RelocateOriginal(ctx context.Context, req *entity.RelocateOriginalRequest) (*entity.RelocateOriginalResponse, error) {
	// Resolve a concrete user-selected regular file under its current registration.
	if req.GetFileId() <= 0 || req.GetReference() == nil {
		return nil, status.Error(codes.InvalidArgument, "File and original reference are required")
	}
	if library.IsLocationTrashPath(req.Reference.Path) {
		return nil, status.Error(codes.FailedPrecondition, usertext.Describe(usertext.With(errors.New("move the file out of Trash before associating it"), "This file is in Trash. Move it out of Trash first.")))
	}
	location, full, info, err := s.api.exe.ResolveLocationEntry(ctx, req.Reference)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, status.Error(codes.InvalidArgument, usertext.Describe(usertext.With(errors.New("select an ordinary file"), "This is not a regular file. Select a regular file.")))
	}

	// Publish the selected path's current facts without changing its bytes.
	observation, err := executor.InspectOriginal(req.Reference.Path, full, info)
	if err != nil {
		return nil, err
	}
	if err := s.api.lib.RelocateOriginal(ctx, req.FileId, location.ID, observation, req.GetDryrun()); err != nil {
		return nil, err
	}

	// Return the File detail, refreshed unless this was a dry run.
	detail, err := s.Get(ctx, &entity.GetFileRequest{Reference: &entity.FileOperationRef{Target: &entity.FileOperationRef_FileId{FileId: req.FileId}}})
	if err != nil {
		return nil, err
	}
	return &entity.RelocateOriginalResponse{Detail: detail.Detail}, nil
}
