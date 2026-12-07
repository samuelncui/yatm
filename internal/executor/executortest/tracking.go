package executortest

import (
	"runtime"
	"testing"

	"github.com/samuelncui/yatm/internal/executor"
)

// NativeIdentity reports whether the Executor derives a native tracking key for the files of
// directory, which needs a filesystem with a stable identity. Darwin always reports a volume UUID,
// so a missing key there is a defect of the tracker and fails the test.
func NativeIdentity(t testing.TB, directory string) bool {
	t.Helper()
	info, err := executor.Lstat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(executor.NewTracker().Observe(directory, info)) != 0 {
		return true
	}
	if runtime.GOOS == "darwin" {
		t.Fatalf("the Executor derived no native tracking key in %s, though its filesystem has a stable identity", directory)
	}
	return false
}

// SkipWithoutNativeIdentity skips a test that relies on native identity when the filesystem holding
// directory has none.
func SkipWithoutNativeIdentity(t testing.TB, directory string) {
	t.Helper()
	if !NativeIdentity(t, directory) {
		t.Skipf("the filesystem holding %s has no stable identity, so its files get no native tracking key", directory)
	}
}
