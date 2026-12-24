package restore

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestRestorePagedReadsDoNotSort(t *testing.T) {
	runner, target, _ := setupVolumeRestore(t, "paged", map[string][]byte{"a/one": []byte("one"), "a/two": []byte("two"), "b/three": []byte("three")})
	resourcetest.CheckPagedReads(t, runner.db)
	require.Equal(t, entity.JobStatus_JOB_STATUS_COMPLETED, runRestore(t, runner, target).Status)
}
