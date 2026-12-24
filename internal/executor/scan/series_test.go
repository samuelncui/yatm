package scan

import (
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/stretchr/testify/require"
)

func TestListingReportsItsSpeed(t *testing.T) {
	// The content a listing reads moves the speed on, at most once a second; a request only reads it.
	r := newProgressRunner(t)
	r.setPhase(entity.JobPhase_JOB_PHASE_INDEXING)
	r.listing = &contentListing{total: executor.Counts{Files: 2, Bytes: 1000}, sampled: time.Now()}
	r.progress.StartSession()
	r.readListed(100)
	progress, err := r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 100, progress.Stage.Completed)
	require.Zero(t, progress.SpeedBytesPerSecond)
	for range 2 {
		time.Sleep(time.Millisecond)
		r.listing.sampled = time.Now().Add(-time.Second)
		r.readListed(100)
	}
	progress, err = r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 300, progress.Stage.Completed)
	require.Positive(t, progress.SpeedBytesPerSecond)
	r.finishListing()
	progress, err = r.progressSnapshot(t.Context())
	require.NoError(t, err)
	require.Nil(t, progress.Stage.Total)
	require.Zero(t, progress.SpeedBytesPerSecond)
}
