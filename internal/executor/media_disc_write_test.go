package executor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestDiscWriteFailsOnAnUnconfiguredDevice(t *testing.T) {
	// The request was checked by CheckWriteTarget; the attempt then fails on the device it does not have.
	exe := setupTestExecutor(t)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })
	session, err := exe.OpenWriteSession(t.Context(), 1, logrus.New(), nil, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Device: "/dev/sr0", ReadBack: proto.Bool(false), Compression: offCompression()})
	require.Nil(t, session)
	require.ErrorContains(t, err, "Disc device is not configured")
}

func TestDiscWriteIdentifiesTheBlankDiscOnceAndNamesItsLabel(t *testing.T) {
	// The burn identifies the disc before it, for blankness and capacity, and asks the burn script
	// for the name as the volume label: the UUID the burn will use when the name is blank.
	for _, test := range []struct {
		name, label string
	}{{"Family 2024", "Family 2024"}, {"", ""}} {
		t.Run(test.name+"/"+test.label, func(t *testing.T) {
			exe := setupTestExecutor(t)
			root := t.TempDir()
			calls, labels := filepath.Join(root, "calls"), filepath.Join(root, "labels")
			exe.useDiscs(devicepkg.DiscScripts{
				Info: writeExecutorTestScript(t, "disc_info", fmt.Sprintf(
					"echo run >> %s\nprintf '{\"identity\":\"\",\"blank\":true,\"capacity_bytes\":%d}' > \"$OUT\"", strconv.Quote(calls), 8<<20)),
				Burn: writeExecutorTestScript(t, "disc_burn", fmt.Sprintf("printf '%%s %%s' \"$VOLUME_ID\" \"$VOLUME_UUID\" > %s", strconv.Quote(labels))),
			}, "/dev/sr0")
			require.NoError(t, exe.beginAttempt(1, func(error) {}))
			t.Cleanup(func() { exe.endAttempt(1) })
			session, err := exe.OpenWriteSession(t.Context(), 1, logrus.New(), nil, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Device: "/dev/sr0", Name: test.name, ReadBack: proto.Bool(false), Compression: offCompression()})
			require.NoError(t, err)
			planned := session.Media()
			if test.name == "" {
				require.Equal(t, planned.Identity, planned.Name, "a blank name is the UUID the burn will use")
			} else {
				require.Equal(t, test.name, planned.Name)
			}
			require.Equal(t, planned.Name, planned.Profile.GetLabel())
			require.EqualValues(t, 8<<20, planned.CapacityBytes)

			// The burn script receives the name as the label; the post-burn identification is the second run.
			target, err := session.Target("one.txt", 1)
			require.NoError(t, err)
			target.Copied("/source/one.txt")
			_, err = session.Finalize(t.Context(), nil)
			require.ErrorContains(t, err, "the burned disc reports no identity")
			burned, err := os.ReadFile(labels)
			require.NoError(t, err)
			require.Equal(t, planned.Name+" "+strings.ReplaceAll(planned.Identity, "-", ""), string(burned))
			runs, err := os.ReadFile(calls)
			require.NoError(t, err)
			require.Equal(t, "run\nrun\n", string(runs))
		})
	}
}

func TestDiscWriteRefusesADiscThatIsNotBlankOrHasNoCapacity(t *testing.T) {
	for _, test := range []struct{ report, err string }{
		{`{"identity":"2024","format":"iso9660","blank":false,"capacity_bytes":100}`, "is not blank"},
		{`{"identity":"","blank":true}`, "Disc info is incomplete"},
		{`{"blank":true,"capacity_bytes":100}`, "missing identity field"},
	} {
		t.Run(test.err, func(t *testing.T) {
			exe := setupTestExecutor(t)
			exe.useDiscs(devicepkg.DiscScripts{Info: writeExecutorTestScript(t, "disc_info", "printf '%s' '"+test.report+"' > \"$OUT\"")}, "/dev/sr0")
			require.NoError(t, exe.beginAttempt(1, func(error) {}))
			t.Cleanup(func() { exe.endAttempt(1) })
			session, err := exe.OpenWriteSession(t.Context(), 1, logrus.New(), nil, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Device: "/dev/sr0", ReadBack: proto.Bool(false), Compression: offCompression()})
			require.Nil(t, session)
			require.ErrorContains(t, err, test.err)
		})
	}
}
