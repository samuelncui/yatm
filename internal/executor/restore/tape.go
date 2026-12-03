package restore

import (
	"context"
	"path/filepath"

	"github.com/samuelncui/acp"
)

func (a *jobRestoreRunner) restoreEventHandler(ctx context.Context) acp.EventHandler {
	return func(event acp.Event) {
		switch value := event.(type) {
		case *acp.EventUpdateProgress:
			a.progress.Get().UpdateSessionCurrent(value.Bytes, value.Files)
			// The event that advances the work counters also samples the copy stage, so the estimate
			// is produced by work rather than by a client polling.
			a.progress.Sample(a.Phase(), a.stageKey)
		case *acp.EventReportError:
			a.logger.WithContext(ctx).Errorf("restore copy error, source=%q target=%q error=%q", value.Error.Src, value.Error.Dst, value.Error.Err)
		}
	}
}

func (a *jobRestoreRunner) restoreTarget(relative string) string {
	return filepath.Join(a.destination.GetRootPath(), filepath.FromSlash(a.destination.GetPath()), filepath.FromSlash(relative))
}
