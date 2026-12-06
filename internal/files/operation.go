package files

import (
	"context"

	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource"
)

type operation struct {
	*resource.TemporaryDB
	exe *executor.Executor
	// locations holds the registered Locations, listed once for all of the operation's guards.
	locations []*library.Location
}

// registeredLocations lists the registered Locations on first use.
func (r *operation) registeredLocations(ctx context.Context) ([]*library.Location, error) {
	if r.locations != nil {
		return r.locations, nil
	}
	locations := make([]*library.Location, 0)
	var after int64
	for {
		page, more, err := r.exe.Lib().ListLocations(ctx, library.LocationListFilter{AfterID: after, Limit: batchSize})
		if err != nil {
			return nil, err
		}
		locations = append(locations, page...)
		if !more || len(page) == 0 {
			break
		}
		after = page[len(page)-1].ID
	}
	r.locations = locations
	return locations, nil
}

func newOperation(ctx context.Context, exe *executor.Executor) (*operation, error) {
	// The request owns its disposable manifest through result delivery.
	temporary, err := resource.OpenTemporaryDB(exe.Paths().Work, "file-operation-")
	if err != nil {
		return nil, err
	}
	return &operation{TemporaryDB: temporary, exe: exe}, nil
}
