package apis

import (
	"context"

	"github.com/samuelncui/yatm/entity"
)

func (s *mediaService) ListDevices(ctx context.Context, req *entity.ListDevicesRequest) (*entity.ListDevicesResponse, error) {
	devices := s.api.exe.ListDevices()
	return &entity.ListDevicesResponse{Devices: append(devices, s.api.exe.VolumeDevices(ctx)...), ScriptGroups: s.api.exe.ScriptGroups()}, nil
}
