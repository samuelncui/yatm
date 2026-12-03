package executor

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/device/tape/tapetest"
	"github.com/stretchr/testify/require"
)

// openLTFSRead opens an LTFS read Session through the Job admission on the public-protocol fixture,
// with the Device's read order frozen at admission and every Tape script a no-op.
func openLTFSRead(t *testing.T, readOrder entity.TapeReadOrder) (*tapetest.MapDrive, func(context.Context) error, error) {
	t.Helper()
	exe := setupTestExecutor(t)
	fixture := &tapetest.MapDrive{ReportingDrive: &tapetest.ReportingDrive{Drive: tapetest.NewDrive()},
		Endpoints: []tape.WrapEndpoint{{Partition: 0, Object: 99}, {Partition: 0, Wrap: 1, Object: 180}}}
	exe.useTapes(devicepkg.TapeScripts{
		ReadInfo: writeExecutorTestScript(t, "identity", `printf '%s\n' '{"barcode":"ABC001"}' > "$OUT"`),
		Encrypt:  writeExecutorTestScript(t, "encrypted", ":"),
		Mount:    writeExecutorTestScript(t, "mounted", ":"), Umount: writeExecutorTestScript(t, "unmounted", ":"),
	}, fixture)
	require.NoError(t, exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { exe.endAttempt(1) })
	ctx := context.WithValue(t.Context(), deviceSettingsKey{}, &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{
		Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadOrder: readOrder}},
	}}})
	profile := entity.NewTapeProfile(nil, "")
	target := &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0",
		ExpectedMediaId: 1, ExpectedIdentity: "ABC001", ExpectedProfile: profile}
	session, err := openRead(ctx, exe.newAttemptFixture(1, nil, nil), target)
	if err != nil {
		return fixture, nil, err
	}
	return fixture, func(ctx context.Context) error { return finalizeErr(session.Finalize(ctx, nil)) }, nil
}

func TestLTFSReadOrderObservationClosesRawAccessBeforeMount(t *testing.T) {
	// Reuse the public-protocol fixture to observe real inspection parsing without a physical device.
	fixture, finalize, err := openLTFSRead(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO)
	require.NoError(t, err)
	require.Equal(t, 1, fixture.Opens)
	require.Equal(t, 1, fixture.Closes)
	require.Empty(t, fixture.LocateCommands)
	require.Zero(t, fixture.Cursor)
	require.Zero(t, fixture.Writes)
	require.Zero(t, fixture.Unloads, "the pre-mount geometry observation never unloads")

	// Native ownership begins only after the optional descriptor has closed; later use consumes copied facts.
	require.Equal(t, fixture.Opens, fixture.Closes)
	require.NoError(t, finalize(t.Context()))
	require.Equal(t, 1, fixture.Opens)
}

func TestLTFSReadOrderLogicalSkipsGeometry(t *testing.T) {
	// LOGICAL never opens the raw descriptor before mount.
	fixture, finalize, err := openLTFSRead(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL)
	require.NoError(t, err)
	require.Zero(t, fixture.Opens)
	require.NoError(t, finalize(t.Context()))
}
