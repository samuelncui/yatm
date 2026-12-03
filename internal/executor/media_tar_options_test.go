package executor

import (
	"context"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	settingspkg "github.com/samuelncui/yatm/internal/settings"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestTapeCapacityDefaultsWithoutSettingsUseFiveSeconds(t *testing.T) {
	// Direct bare backends retain the same defaults without a Settings module or admitted context.
	exe := &Executor{}
	backend := exe.newAttemptFixture(0, nil, nil)
	settings, err := backend.executor.tapeSettings(context.Background(), "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, settings.CapacityPollInterval)
	require.Equal(t, 300*time.Second, settings.PlanningBudget)
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, settings.ReadOrder)
	require.Equal(t, settingspkg.TapeSeedBaseSeconds, settings.MinimumGain)
}

func TestTapeSettingsMapTheAdmittedDeviceSettings(t *testing.T) {
	// The Backend reads the frozen snapshot through one mapping, and a later save changes none of it.
	ctx := context.Background()
	exe := setupTestExecutor(t)
	prefs := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{
		Tape: &entity.TapeDeviceSettings{
			ReadOrder: entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, CapacityPollIntervalSeconds: proto.Uint32(7), ReadPlanningSeconds: proto.Uint32(11),
		},
	}}}}
	_, err := exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)
	admitted, err := exe.withDeviceSettings(ctx)
	require.NoError(t, err)
	prefs.Devices[0].GetTape().ReadOrder = entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL
	prefs.Devices[0].GetTape().CapacityPollIntervalSeconds = proto.Uint32(0)
	prefs.Devices[0].GetTape().ReadPlanningSeconds = proto.Uint32(99)
	_, err = exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)

	frozen, err := exe.tapeSettings(admitted, "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, frozen.ReadOrder)
	require.Equal(t, 7*time.Second, frozen.CapacityPollInterval)
	require.Equal(t, 11*time.Second, frozen.PlanningBudget)
	require.Equal(t, settingspkg.TapeSeedBaseSeconds, frozen.MinimumGain)

	// A fresh operation reads the saved values.
	fresh, err := exe.tapeSettings(ctx, "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, fresh.ReadOrder)
	require.Zero(t, fresh.CapacityPollInterval)
	require.Equal(t, 99*time.Second, fresh.PlanningBudget)
}

func TestTarAppendCapacityPollSettingUsesAdmittedSnapshot(t *testing.T) {
	// A real completed FORMAT provides the immutable APPEND profile; device cadence stays a preference.
	ctx := context.Background()
	exe, backend, fixture, _ := tarFactoryFixture(t)
	fixture.CapacityEOD, fixture.CapacityEW = proto.Uint32(1), proto.Uint32(2)
	prefs := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{
		Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{CapacityPollIntervalSeconds: proto.Uint32(0)}},
	}}}
	_, err := exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)
	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	_, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	admitted, err := exe.withDeviceSettings(ctx)
	require.NoError(t, err)

	// A later saved custom cadence cannot change the admitted APPEND's explicit Off choice.
	prefs.Devices[0].GetTape().CapacityPollIntervalSeconds = proto.Uint32(13)
	_, err = exe.settings.Device.Save(ctx, prefs)
	require.NoError(t, err)
	before := len(fixture.CapacityQueries)
	appendSession, err := openWrite(admitted, backend, &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND})
	require.NoError(t, err)
	tarWriteFixtureMember(t, appendSession, "appended", []byte("content"))
	_, err = appendSession.Finalize(admitted, nil)
	require.NoError(t, err)
	require.Len(t, fixture.CapacityQueries, before+3, "only pre-script inspection, post-script inspection and prepared capacity are queried while Off")

	// Direct backend contexts see current Device settings; the admitted snapshot keeps its own.
	direct, err := backend.executor.tapeSettings(ctx, "/dev/nst0")
	require.NoError(t, err)
	require.Equal(t, 13*time.Second, direct.CapacityPollInterval)
	frozen, err := backend.executor.tapeSettings(admitted, "/dev/nst0")
	require.NoError(t, err)
	require.Zero(t, frozen.CapacityPollInterval)
}

func TestCheckTarWriteReportsAttemptResolution(t *testing.T) {
	// A completed real FORMAT registers ABC001; the requested writes are answered without opening hardware.
	ctx := context.Background()
	exe, backend, fixture, _ := tarFactoryFixture(t)
	write, err := openWrite(ctx, backend, tarFormatTarget(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE))
	require.NoError(t, err)
	tarWriteFixtureMember(t, write, "seed", []byte("seed"))
	result, err := write.Finalize(ctx, nil)
	require.NoError(t, err)
	_, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: result.Media.Kind, Identity: result.Media.Identity, Profile: result.Media.Profile})
	require.NoError(t, err)
	_, err = exe.Lib().CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "ABC003", Name: "ABC003", Profile: entity.NewTapeProfile(nil, "")})
	require.NoError(t, err)
	opens := fixture.Opens

	target := func(barcode string, mode entity.ArchiveWriteMode, options *entity.TarFormat) *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: barcode, Name: "Checked", Mode: mode, Profile: tarProfile(options)}
	}
	variable, fixed := entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum()
	concrete := func() *entity.TarFormat {
		return &entity.TarFormat{RecordMode: variable, RecordBytes: proto.Uint32(524288)}
	}
	format, appendMode := entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND
	for _, tc := range []struct {
		name     string
		report   *entity.InspectDeviceResponse
		target   *entity.ArchiveMediaTarget
		rejected string
	}{
		{name: "explicit options", report: &entity.InspectDeviceResponse{}, target: target("ABC002", format, concrete())},
		{name: "explicit fixed options", report: &entity.InspectDeviceResponse{},
			target: target("ABC002", format, &entity.TarFormat{RecordMode: fixed, RecordBytes: proto.Uint32(1048576)})},
		{name: "FORMAT without a format", report: &entity.InspectDeviceResponse{},
			target:   &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC002", Name: "Checked", Mode: format},
			rejected: "FORMAT requires a Tape format"},
		{name: "FORMAT without options", report: &entity.InspectDeviceResponse{}, target: target("ABC002", format, nil),
			rejected: "tar Media profile must set the record mode and record bytes"},
		{name: "FORMAT without record mode", report: &entity.InspectDeviceResponse{},
			target:   target("ABC002", format, &entity.TarFormat{RecordBytes: proto.Uint32(1048576)}),
			rejected: "tar Media profile must set the record mode and record bytes"},
		{name: "FORMAT without record bytes", report: &entity.InspectDeviceResponse{},
			target:   target("ABC002", format, &entity.TarFormat{RecordMode: variable}),
			rejected: "tar Media profile must set the record mode and record bytes"},
		{name: "FORMAT on existing Media", report: &entity.InspectDeviceResponse{}, target: target("ABC001", format, concrete()),
			rejected: "Tape already exists in the Library; delete its Media metadata explicitly before formatting"},
		{name: "APPEND uses the immutable profile", report: &entity.InspectDeviceResponse{}, target: target("ABC001", appendMode, nil)},
		{name: "APPEND identity mismatch", report: &entity.InspectDeviceResponse{}, target: target("ABC002", appendMode, nil),
			rejected: "APPEND requires available registered Tape Media"},
		{name: "APPEND of an unregistered barcode naming LTFS", report: &entity.InspectDeviceResponse{},
			target:   &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC002", Name: "Checked", Mode: appendMode, Profile: entity.NewTapeProfile(nil, "")},
			rejected: "APPEND requires available registered Tape Media"},
		{name: "APPEND naming another format than the record's", report: &entity.InspectDeviceResponse{},
			target:   &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: "/dev/nst0", Identity: "ABC001", Name: "Checked", Mode: appendMode, Profile: entity.NewTapeProfile(nil, "")},
			rejected: "APPEND format differs from the immutable Tape profile"},
		{name: "APPEND naming tar on an LTFS record", report: &entity.InspectDeviceResponse{}, target: target("ABC003", appendMode, concrete()),
			rejected: "APPEND format differs from the immutable Tape profile"},
		{name: "APPEND options conflict", report: &entity.InspectDeviceResponse{}, target: target("ABC001", appendMode, &entity.TarFormat{RecordBytes: proto.Uint32(8192)}),
			rejected: "APPEND options differ from the immutable Tape profile"},
		{name: "optional diagnostic failure", report: &entity.InspectDeviceResponse{Reason: entity.DeviceReason_DEVICE_REASON_UNSUPPORTED},
			target: target("ABC001", appendMode, nil)},
		{name: "unloaded cartridge", report: &entity.InspectDeviceResponse{Reason: entity.DeviceReason_DEVICE_REASON_NO_MEDIUM, Detail: "Tape command failed",
			Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{MediumPresent: proto.Bool(false)}}},
			target: target("ABC002", format, concrete())},
		{name: "busy device", report: &entity.InspectDeviceResponse{Device: &entity.DeviceSummary{Busy: true}, Reason: entity.DeviceReason_DEVICE_REASON_BUSY, Detail: "Tape device is in use"},
			target:   target("ABC002", format, concrete()),
			rejected: "Tape device is unavailable: Tape device is in use"},
		{name: "write protected", report: &entity.InspectDeviceResponse{Report: &entity.InspectDeviceResponse_Tape{Tape: &entity.TapeDeviceReport{WriteProtected: proto.Bool(true)}}},
			target:   target("ABC001", appendMode, nil),
			rejected: "Tape device is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := proto.Clone(tc.target).(*entity.ArchiveMediaTarget)
			exe.CheckTarWrite(ctx, tc.report, request)
			require.True(t, proto.Equal(tc.target, request), "the request is not modified")
			require.Equal(t, tc.rejected == "", tc.report.Writable)
			if tc.rejected != "" {
				require.Contains(t, tc.report.WriteDetail, tc.rejected)
			} else {
				require.Empty(t, tc.report.WriteDetail)
			}
			require.Equal(t, opens, fixture.Opens)
		})
	}
}

// tarProfile is a tar Tape profile; absent options leave the record policy empty.
func tarProfile(options *entity.TarFormat) *entity.MediaProfile {
	if options == nil {
		options = &entity.TarFormat{}
	}
	return entity.NewTapeProfile(options, "")
}
