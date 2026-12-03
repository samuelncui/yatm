package scan

import (
	"context"
	"os"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func TestWalkHidesYATMManagedEntries(t *testing.T) {
	// The default Location Ignore rules hide YATM-managed entries; a running walk decides from
	// those rules, so a directory created after the walk started is still hidden.
	ctx := context.Background()
	exe, source := setupAnalyze(t)
	source.Config.Ignore = &entity.IgnoreRules{Format: "gitignore", Text: library.DefaultLocationIgnore}
	_, err := exe.Lib().UpdateLocation(ctx, source)
	require.NoError(t, err)

	writeAnalyzeFile(t, source, "file.txt", "ordinary")
	writeAnalyzeFile(t, source, ".yatm-fileops-staged/must-not-index", "temporary")

	var walked []string
	require.NoError(t, walk(ctx, exe, source, "", 0, func(relative string, _ os.FileInfo) error {
		walked = append(walked, relative)
		return nil
	}))
	require.Equal(t, []string{"file.txt"}, walked)

	// Ignore is visibility, not permission: an explicit path stays accessible.
	_, _, err = exe.CheckLocationPath(source, ".yatm-fileops-staged/must-not-index")
	require.NoError(t, err)
}

func TestDefaultLocationIgnoreHasNoTrashMarker(t *testing.T) {
	// A new registration no longer hides a leftover Trash marker: it is an ordinary entry.
	require.NotContains(t, library.DefaultLocationIgnore, ".yatm-trash")
	require.Equal(t, library.DefaultLocationIgnore, library.WithDefaultLocationIgnore(nil).Text)

	// Saved ignore text is kept as is.
	saved := &entity.IgnoreRules{Format: "gitignore", Text: ".yatm-trash\n"}
	require.Same(t, saved, library.WithDefaultLocationIgnore(saved))
}
