package executor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disc/disctest"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestDiscReadIdentifiesTheDiscOnceAndFinalizeAsksTheDriveNothing(t *testing.T) {
	// The attempt's one identification serves the Session; Finalize only unmounts, even with the disc gone.
	ctx := context.Background()
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	counter := filepath.Join(t.TempDir(), "calls")
	f.scripts.Info = writeExecutorTestScript(t, "disc_info", fmt.Sprintf("echo run >> %s\nexec %s", strconv.Quote(counter), strconv.Quote(disctest.DiscInfo(t))))
	f.setScripts(f.scripts)
	session, err := openRead(ctx, f.exe.newAttemptFixture(1, nil, nil), f.target)
	require.NoError(t, err)
	require.NoError(t, os.Remove(f.device))
	require.NoError(t, finalizeErr(session.Finalize(ctx, nil)))
	require.FileExists(t, f.unmount)
	calls, err := os.ReadFile(counter)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(calls))
}

// newDiscBurnedSession opens a write Session without read-back on a blank disc and accepts one copy.
// The burn script succeeds, and identifying the burned disc runs afterInfo, which reports the
// fixture's disc by default, the identity the burn would set.
func newDiscBurnedSession(t *testing.T, afterInfo, umountBody string) (*discFixture, mediapkg.WriteSession) {
	t.Helper()
	f := newDiscFixture(t, discFixtureMount, discFixtureUmount)
	if afterInfo == "" {
		afterInfo = "exec " + strconv.Quote(disctest.DiscInfo(t))
	}
	runs := filepath.Join(t.TempDir(), "runs")
	f.infoRuns = runs
	info := writeExecutorTestScript(t, "disc_info", fmt.Sprintf(`n=$(cat %[1]s 2>/dev/null || echo 0)
echo $((n+1)) > %[1]s
if [ "$n" = 0 ]; then
printf '{"identity":"","blank":true,"capacity_bytes":8388608}' > "$OUT"
exit 0
fi
%[2]s`, strconv.Quote(runs), afterInfo))
	burn := writeExecutorTestScript(t, "disc_burn", "exit 0")
	umount := writeExecutorTestScript(t, "disc_umount", fmt.Sprintf("echo \"$DEVICE\" >> %s\n%s", strconv.Quote(f.unmount), umountBody))
	f.setScripts(devicepkg.DiscScripts{Info: info, Burn: burn, Umount: umount})
	return f, f.openBurn(t)
}

// openBurn opens the write Session of the fixture's disc and accepts one copy.
func (f *discFixture) openBurn(t *testing.T) mediapkg.WriteSession {
	t.Helper()
	s, err := f.exe.OpenWriteSession(t.Context(), 1, nil, nil, &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Device: f.device,
		Name: "Archive", ReadBack: proto.Bool(false), Compression: offCompression(),
	})
	require.NoError(t, err)
	target, err := s.Target("one.txt", 1)
	require.NoError(t, err)
	target.Copied("/source/one.txt")
	return s
}

func TestDiscWriteTakesTheIdentityTheBurnedDiscReports(t *testing.T) {
	ctx := context.Background()

	// The burned disc is identified once; the Disc takes its identity and label, with no comparison
	// with the planned UUID, and the unmount script runs once.
	f, s := newDiscBurnedSession(t, "", "")
	result, err := s.Finalize(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, result.ReadBack)
	require.Equal(t, "2024-03-04-05-06-07-08", result.Media.Identity)
	require.Equal(t, "PHOTOS", result.Media.Profile.GetLabel())
	require.Equal(t, "Archive", result.Media.Name)
	unmounted, err := os.ReadFile(f.unmount)
	require.NoError(t, err)
	require.Equal(t, f.device+"\n", string(unmounted))
	runs, err := os.ReadFile(f.infoRuns)
	require.NoError(t, err)
	require.Equal(t, "2\n", string(runs), "one identification of the blank disc and one of the burned disc")

	// A disc that reports no identity makes the write unusable, and the unmount still runs.
	f, s = newDiscBurnedSession(t, `printf '{"identity":"","blank":true,"capacity_bytes":8388608}' > "$OUT"`, "")
	result, err = s.Finalize(ctx, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
	require.ErrorContains(t, err, "the burned disc reports no identity")
	require.FileExists(t, f.unmount)

	// So does a report without the format an identity requires, or a failed script.
	_, s = newDiscBurnedSession(t, `printf '{"identity":"2024"}' > "$OUT"`, "")
	result, err = s.Finalize(ctx, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
	require.ErrorContains(t, err, "format must be iso9660 or udf")
	_, s = newDiscBurnedSession(t, "exit 1", "")
	_, err = s.Finalize(ctx, nil)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)

	// A failed unmount makes the write unusable and retains the drive.
	_, s = newDiscBurnedSession(t, "", "exit 1")
	result, err = s.Finalize(ctx, nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, mediapkg.ErrFinalizeUnusable)
	require.ErrorContains(t, err, "unmount Disc failed")
}
