package apis_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// scriptHold stops the next run of a script until it is released, so that the request which runs the
// script keeps its device's lease while a test asks for the same device.
type scriptHold struct{ dir string }

// holdableScript wraps script. Its runs pass through unless a hold armed the wrapper, and then the
// first run to arrive waits.
func holdableScript(t *testing.T, script string) (string, *scriptHold) {
	t.Helper()
	hold := &scriptHold{dir: t.TempDir()}
	wrapper := filepath.Join(hold.dir, "wrapper")
	body := fmt.Sprintf(`#!/bin/sh
if mv %[1]s %[2]s 2>/dev/null; then
	: > %[3]s
	while [ ! -e %[4]s ]; do sleep 0.02; done
fi
exec %[5]s "$@"
`, strconv.Quote(filepath.Join(hold.dir, "armed")), strconv.Quote(filepath.Join(hold.dir, "taken")),
		strconv.Quote(filepath.Join(hold.dir, "started")), strconv.Quote(filepath.Join(hold.dir, "released")), strconv.Quote(script))
	require.NoError(t, os.WriteFile(wrapper, []byte(body), 0o755))
	return wrapper, hold
}

// hold runs call, which must reach the script, and returns once the script waits. The returned release
// lets it continue and reports what call returned; the test's cleanup releases it too.
func (h *scriptHold) hold(t *testing.T, call func() error) (release func() error) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.dir, "armed"), nil, 0o600))
	result := make(chan error, 1)
	go func() { result <- call() }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(h.dir, "started"))
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the held request never reached its script")

	var once sync.Once
	var err error
	release = func() error {
		once.Do(func() {
			require.NoError(t, os.WriteFile(filepath.Join(h.dir, "released"), nil, 0o600))
			err = <-result
		})
		return err
	}
	t.Cleanup(func() { _ = release() })
	return release
}
