package media

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeTestScript writes an executable shell script made of body into a new temporary directory.
func writeTestScript(t *testing.T, name, body string) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), name)
	writeTestScriptAt(t, filename, body)
	return filename
}

func writeTestScriptAt(t *testing.T, filename, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filename, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755))
}
