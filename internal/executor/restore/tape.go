package restore

import (
	"context"
	"path/filepath"

	"github.com/samuelncui/yatm/internal/transfer"
)

func (a *jobRestoreRunner) restoreEventHandler(ctx context.Context) transfer.EventHandler {
	return func(event transfer.Event) {
		switch value := event.(type) {
		case *transfer.EventUpdateProgress:
			// What a Media adds to a rebuild is work, but no restored file.
			a.progress.Get().UpdateSessionCurrent(value.Bytes, max(value.Files-a.contributed.Load(), 0))
			// The event that advances the work counters also samples the copy stage, so the estimate
			// is produced by work rather than by a client polling.
			a.progress.Sample(a.Phase(), a.stageKey)
		}
	}
}

func (a *jobRestoreRunner) restoreTarget(relative string) string {
	return filepath.Join(a.destination.GetRootPath(), filepath.FromSlash(a.destination.GetPath()), filepath.FromSlash(relative))
}
