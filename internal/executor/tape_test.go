package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeExecutorTestScript(t *testing.T, name, body string) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), name)
	writeExecutorTestScriptAt(t, filename, body)
	return filename
}

func writeExecutorTestScriptAt(t *testing.T, filename, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filename, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o755))
}
