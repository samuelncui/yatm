package restore

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// stageTestOutputs leaves the outputs of copies as an attempt does whose Media then failed to finalize.
func stageTestOutputs(t *testing.T, runner *jobRestoreRunner, copies []*copyCandidate, contents map[string][]byte) {
	t.Helper()
	for _, copy := range copies {
		require.NoError(t, runner.beginOutput(context.Background(), copy))
		writeOutput(t, runner, copy, contents[copy.MediaPath])
		require.NoError(t, completeCandidate(t, runner, copy, transfer.Result{Size: copy.Size, SHA256: signatureHash(copy.Signature),
			Targets: []transfer.TargetResult{{Path: runner.restoreTarget(copy.TargetPath)}}}))
	}
}
