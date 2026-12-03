package executor

import (
	"context"

	"github.com/samuelncui/yatm/entity"
)

// VolumeDevices lists the Hard disks a Volume can live on, in the provider's order.
func (e *Executor) VolumeDevices(ctx context.Context) []*entity.DeviceSummary {
	return e.disks.List(ctx)
}

// ScriptGroups reports the configured Script groups in configuration order.
func (e *Executor) ScriptGroups() []*entity.ScriptGroup {
	return e.disks.ScriptGroups()
}
