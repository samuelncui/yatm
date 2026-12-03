package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/stretchr/testify/require"
)

func TestCancelledTapeMountCompletesPhysicalRelease(t *testing.T) {
	for _, releaseFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("release-fails-%t", releaseFails), func(t *testing.T) {
			// Stand-in scripts expose the window after mount but before its command returns.
			root := t.TempDir()
			mount, unmount := filepath.Join(root, "mount"), filepath.Join(root, "unmount")
			require.NoError(t, os.WriteFile(mount, []byte("#!/bin/sh\nprintf '%s' \"$MOUNT_POINT\" > \"$TAPE_DIR/mounted\"\nexec /usr/bin/tail -f /dev/null\n"), 0o755))
			exit := 0
			if releaseFails {
				exit = 1
			}
			require.NoError(t, os.WriteFile(unmount, []byte(fmt.Sprintf("#!/bin/sh\nprintf done > \"$TAPE_DIR/released\"\nexit %d\n", exit)), 0o755))
			device := "fixture-device"
			exe := New(nil, nil, nil, []string{device}, Paths{}, Scripts{Tapes: devicepkg.TapeScripts{Mount: mount, Umount: unmount}}, nil)
			require.NoError(t, exe.beginAttempt(1, func(error) {}))
			require.NoError(t, exe.AcquireTapeDevice(context.Background(), 1, device, nil))
			backend := exe.newAttemptFixture(1, nil, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := mustTape(t, backend, device).Mount(ctx, root); done <- err }()
			require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(root, "mounted")); return err == nil }, 5*time.Second, time.Millisecond)
			point, err := os.ReadFile(filepath.Join(root, "mounted"))
			require.NoError(t, err)
			mountPoint := strings.TrimSpace(string(point))
			t.Cleanup(func() { _ = os.Remove(mountPoint) })

			// Cancellation stops the mount command, but not the required release command.
			cancel()
			select {
			case err := <-done:
				require.ErrorContains(t, err, "mount Tape failed")
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled mount did not finish cleanup")
			}
			_, err = os.Stat(filepath.Join(root, "released"))
			require.NoError(t, err)
			exe.endAttempt(1)
			if releaseFails {
				require.Empty(t, exe.ListAvailableDevices())
			} else {
				require.Equal(t, []string{device}, exe.ListAvailableDevices())
				_, err = os.Stat(mountPoint)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestMediaLeaseLivesUntilAttemptEnds(t *testing.T) {
	exe := New(nil, nil, nil, []string{"/dev/nst0"}, Paths{}, Scripts{}, nil)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	require.NoError(t, exe.beginAttempt(2, func(error) {}))
	require.NoError(t, acquireTestVolume(exe, context.Background(), 1, "volume-id", nil))
	require.NoError(t, exe.AcquireTapeDevice(context.Background(), 1, "/dev/nst0", nil))
	require.Empty(t, exe.ListAvailableDevices())

	// One shared resource waits for the holder instead of failing the second Job.
	acquired := make(chan error, 1)
	waited := make(chan struct{})
	go func() {
		acquired <- acquireTestVolume(exe, context.Background(), 2, "volume-id", func() { close(waited) })
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("second Volume lease never reported its wait")
	}
	select {
	case err := <-acquired:
		t.Fatalf("second Volume lease returned while the holder was active, err=%v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Ending the first attempt releases both resources to the waiting and later attempts.
	exe.endAttempt(1)
	select {
	case err := <-acquired:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("second Volume lease did not continue after release")
	}
	require.NoError(t, exe.AcquireTapeDevice(context.Background(), 2, "/dev/nst0", nil))
	exe.endAttempt(2)
	require.Equal(t, []string{"/dev/nst0"}, exe.ListAvailableDevices())
}
