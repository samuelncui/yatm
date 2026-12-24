package archive

import (
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestOnlyAListedTargetIsACopyWithoutAnIdentifier(t *testing.T) {
	runner := &jobArchiveRunner{}
	now := time.Unix(1780000000, 0)
	result := transfer.Result{Size: 7, Mode: 0644, ModTime: now, WriteTime: now, SHA256: make([]byte, 32)}
	newItem := func(target mediapkg.TargetRef, targetPath string) *copyItem {
		return &copyItem{mediaTarget: target, item: &Item{ID: 1, TargetPath: targetPath, Data: &entity.ArchiveManifestFile{SourcePath: "source"}}}
	}

	// A listed copy is only read and hashed: the engine gets no target and reports none.
	listed := newItem(mediapkg.TargetRef{Listed: true, MediaPath: "file"}, "file")
	require.Empty(t, listed.Targets())
	require.Empty(t, listed.ContentTargets())
	outcome, err := runner.acceptCopyResult(listed, result)
	require.NoError(t, err)
	require.Equal(t, "file", outcome.mediaPath)

	// A target that is not listed is a copy the engine is asked for, and a result without its target fails.
	written := newItem(mediapkg.TargetRef{Path: "file"}, "file")
	_, err = runner.acceptCopyResult(written, result)
	require.ErrorContains(t, err, "no target result")
}
