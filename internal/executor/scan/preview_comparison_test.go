package scan

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestMediaScanPreviewSkippedCountExcludesRowsTheComparisonAdds(t *testing.T) {
	// More listed files than Preview has slots keep its feed waiting while the comparison adds the
	// unread entries of an incomplete listing; Preview never reaches them, so none counts as skipped.
	names := make([]string, previewConcurrency+1)
	for i := range names {
		names[i] = fmt.Sprintf("file-%02d.jpg", i)
	}
	release := make(chan struct{})
	previews := &scanPreviewer{before: func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	l := newListingRunWithPreview(t, previews, append(names, "unlisted.jpg")...)
	l.config.Spec.PreviewPolicy = entity.PreviewPolicy_PREVIEW_POLICY_MISSING_ONLY

	// Preview resumes only once the comparison has added the unlisted copy and the skipped directory.
	go func() {
		defer close(release)
		for range 5000 {
			var count int64
			if l.r.db.Model(&Entry{}).Where("observed_unread = ?", true).Count(&count).Error == nil && count == 2 {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	require.NoError(t, l.run(append(eventFiles(names...), eventDirectories(1)...)))
	require.Len(t, l.rows(), len(names)+2)
	require.Zero(t, l.r.previewOutcomes.skipped)
	require.EqualValues(t, len(names), l.r.previewOutcomes.ready)
}
