package settings

import (
	"context"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// equalStored compares a saved value with a value read back, which also carries the built-in sets.
func equalStored(want, got *entity.DeviceSettings) bool {
	got = proto.Clone(got).(*entity.DeviceSettings)
	got.BuiltinReadParameters, got.BuiltinCompression = nil, nil
	return proto.Equal(want, got)
}

func deviceTestValue() *entity.DeviceSettings {
	return &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/inactive",
		Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{DefaultFormat: proto.String("tar_pax_v1"),
			TarFormat: &entity.TarFormat{RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(),
				RecordBytes: proto.Uint32(262144)}}}}}}
}

func TestDeviceSettingsRetainOptionsAndInactiveEntries(t *testing.T) {
	// Missing Settings resolve to the tar chooser preference without creating a registry.
	module := testModule(t)
	ctx := context.Background()
	absent, err := module.Device.Read(ctx)
	require.NoError(t, err)
	require.False(t, absent.Present)
	require.Equal(t, "tar_pax_v1", entity.TapeDefaultFormat(entity.TapeDefaults(absent.Value, "/dev/inactive")))
	value := deviceTestValue()
	saved, err := module.Device.Save(ctx, value)
	require.NoError(t, err)
	saved.Devices[0].GetTape().TarFormat.RecordBytes = nil

	// Saving inactive entries needs no hardware and preserves explicit options through protobuf JSON.
	stored, err := module.Device.Read(ctx)
	require.NoError(t, err)
	require.True(t, stored.Present)
	require.True(t, equalStored(value, stored.Value))
	defaults := entity.TapeDefaults(stored.Value, "/dev/inactive")
	require.EqualValues(t, 262144, defaults.TarFormat.GetRecordBytes())
	defaults.TarFormat.RecordBytes = proto.Uint32(512)
	require.EqualValues(t, 262144, stored.Value.Devices[0].GetTape().TarFormat.GetRecordBytes())
}

func TestDeviceSettingsRoundTripTarFormat(t *testing.T) {
	module := testModule(t)
	ctx := context.Background()
	_, err := module.Device.Save(ctx, deviceTestValue())
	require.NoError(t, err)
	var stored row
	require.NoError(t, module.Device.db.Where(&row{Key: module.Device.definition.key}).First(&stored).Error)
	require.Contains(t, string(stored.Value), `"tarFormat"`)
	read, err := module.Device.Read(ctx)
	require.NoError(t, err)
	require.True(t, equalStored(deviceTestValue(), read.Value))
	require.EqualValues(t, 262144, read.Value.Devices[0].GetTape().GetTarFormat().GetRecordBytes())
}

func TestDeviceSettingsRejectInvalidStructure(t *testing.T) {
	for name, mutate := range map[string]func(*entity.DeviceSettings){
		"blank key": func(v *entity.DeviceSettings) { v.Devices[0].Device = " " },
		"duplicate key": func(v *entity.DeviceSettings) {
			v.Devices = append(v.Devices, proto.Clone(v.Devices[0]).(*entity.DeviceConfig))
		},
		"missing branch":     func(v *entity.DeviceSettings) { v.Devices[0].Options = nil },
		"unknown format":     func(v *entity.DeviceSettings) { v.Devices[0].GetTape().DefaultFormat = proto.String("unknown") },
		"unknown read order": func(v *entity.DeviceSettings) { v.Devices[0].GetTape().ReadOrder = entity.TapeReadOrder(99) },
		"unspecified mode": func(v *entity.DeviceSettings) {
			v.Devices[0].GetTape().TarFormat.RecordMode = entity.TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED.Enum()
		},
		"unaligned size": func(v *entity.DeviceSettings) { v.Devices[0].GetTape().TarFormat.RecordBytes = proto.Uint32(513) },
		"size above 4 MiB": func(v *entity.DeviceSettings) {
			v.Devices[0].GetTape().TarFormat.RecordBytes = proto.Uint32(4<<20 + 512)
		},
	} {
		t.Run(name, func(t *testing.T) {
			value := deviceTestValue()
			mutate(value)
			require.Error(t, ValidateDevice(value))
		})
	}
}

func TestDeviceReadOrderDefaultsAndOfflinePersistence(t *testing.T) {
	// Read settings remain deployment Settings, including inactive devices, rather than cartridge metadata.
	module := testModule(t)
	ctx := context.Background()
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, TapeDefaultReadOrder(nil))
	for _, order := range []entity.TapeReadOrder{entity.TapeReadOrder_TAPE_READ_ORDER_UNSPECIFIED, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO} {
		value := deviceTestValue()
		value.Devices[0].GetTape().ReadOrder = order
		_, err := module.Device.Save(ctx, value)
		require.NoError(t, err)
		stored, err := module.Device.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, order, stored.Value.Devices[0].GetTape().ReadOrder)
		defaults := entity.TapeDefaults(stored.Value, "/dev/inactive")
		if order == entity.TapeReadOrder_TAPE_READ_ORDER_UNSPECIFIED {
			require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL, TapeDefaultReadOrder(defaults))
		} else {
			require.Equal(t, order, TapeDefaultReadOrder(defaults))
		}
		defaults.ReadOrder = entity.TapeReadOrder_TAPE_READ_ORDER_LOGICAL
		require.Equal(t, order, stored.Value.Devices[0].GetTape().ReadOrder)
	}
}

func TestTapeCapacityPollIntervalDefaultsAndValidBounds(t *testing.T) {
	// The default applies without a Device setting, while explicit zero stays Off.
	require.Equal(t, 5*time.Second, TapeCapacityPollInterval(nil))
	for _, test := range []struct {
		name    string
		seconds *uint32
		want    time.Duration
	}{
		{name: "absent preference", want: 5 * time.Second},
		{name: "explicit Off", seconds: proto.Uint32(0)},
		{name: "minimum", seconds: proto.Uint32(5), want: 5 * time.Second},
		{name: "custom", seconds: proto.Uint32(17), want: 17 * time.Second},
		{name: "above one hour", seconds: proto.Uint32(3601), want: 3601 * time.Second},
		{name: "uint32 maximum", seconds: proto.Uint32(^uint32(0)), want: time.Duration(^uint32(0)) * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Valid Device settings resolve without mutating or opening the inactive device.
			value := deviceTestValue()
			value.Devices[0].GetTape().CapacityPollIntervalSeconds = test.seconds
			require.Equal(t, test.want, TapeCapacityPollInterval(value.Devices[0].GetTape()))
			require.NoError(t, ValidateDevice(value))
		})
	}
}

func TestDeviceCapacityPollIntervalOfflinePersistenceAndIsolation(t *testing.T) {
	// Existing chooser defaults stay intact while absent capacity policy resolves without persistence.
	module := testModule(t)
	ctx := context.Background()
	absent, err := module.Device.Read(ctx)
	require.NoError(t, err)
	require.False(t, absent.Present)
	require.Equal(t, "tar_pax_v1", entity.TapeDefaultFormat(entity.TapeDefaults(absent.Value, "/dev/inactive")))
	require.Equal(t, 5*time.Second, TapeCapacityPollInterval(entity.TapeDefaults(absent.Value, "/dev/inactive")))

	// Saving an inactive device preserves an explicit zero in the existing protobuf JSON group.
	value := deviceTestValue()
	value.Devices[0].GetTape().CapacityPollIntervalSeconds = proto.Uint32(0)
	saved, err := module.Device.Save(ctx, value)
	require.NoError(t, err)
	*saved.Devices[0].GetTape().CapacityPollIntervalSeconds = 17
	stored, err := module.Device.Read(ctx)
	require.NoError(t, err)
	require.True(t, equalStored(value, stored.Value))
	var document row
	require.NoError(t, module.db.Where(&row{Key: "devices"}).First(&document).Error)
	require.Contains(t, string(document.Value), `"capacityPollIntervalSeconds":0`)
	defaults := entity.TapeDefaults(stored.Value, "/dev/inactive")
	require.NotNil(t, defaults.CapacityPollIntervalSeconds)
	require.Zero(t, TapeCapacityPollInterval(defaults))
	*defaults.CapacityPollIntervalSeconds = 5
	require.Zero(t, stored.Value.Devices[0].GetTape().GetCapacityPollIntervalSeconds())

	// Invalid short cadences cannot replace the saved Off, including for inactive devices.
	for seconds := uint32(1); seconds < 5; seconds++ {
		invalid := deviceTestValue()
		invalid.Devices[0].GetTape().CapacityPollIntervalSeconds = proto.Uint32(seconds)
		_, err := module.Device.Save(ctx, invalid)
		require.ErrorIs(t, err, ErrInvalid)
		current, err := module.Device.Current(ctx)
		require.NoError(t, err)
		require.True(t, equalStored(value, current))
	}

	// Replacing explicit Off with an omitted preference restores the default without storing five.
	value.Devices[0].GetTape().CapacityPollIntervalSeconds = nil
	_, err = module.Device.Save(ctx, value)
	require.NoError(t, err)
	current, err := module.Device.Current(ctx)
	require.NoError(t, err)
	require.Nil(t, current.Devices[0].GetTape().CapacityPollIntervalSeconds)
	require.Equal(t, 5*time.Second, TapeCapacityPollInterval(current.Devices[0].GetTape()))
}

func TestDiscReadBackDefaultsOnAndValidates(t *testing.T) {
	value := &entity.DeviceSettings{Devices: []*entity.DeviceConfig{
		{Device: "/dev/sr0", Options: &entity.DeviceConfig_Disc{Disc: &entity.DiscDeviceSettings{ReadBack: proto.Bool(false)}}},
		{Device: "/dev/sr1", Options: &entity.DeviceConfig_Disc{Disc: &entity.DiscDeviceSettings{}}},
		{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{}}},
	}}
	require.NoError(t, ValidateDevice(value))

	// Only an explicit false turns read-back off; an absent setting or entry keeps it on.
	require.False(t, entity.DiscReadBack(value, "/dev/sr0"))
	require.True(t, entity.DiscReadBack(value, "/dev/sr1"))
	require.True(t, entity.DiscReadBack(value, "/dev/sr9"))
	require.True(t, entity.DiscReadBack(value, "/dev/nst0"))

	// An entry must still hold the settings of one device kind.
	require.ErrorContains(t, ValidateDevice(&entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/sr2"}}}), "Device settings are missing")
}

func TestDeviceGroupOwnsBuiltinReadParameters(t *testing.T) {
	// The group attaches the built-in sets to every value it returns and never stores them.
	module := testModule(t)
	ctx := context.Background()
	builtin := BuiltinTapeReadParameters()
	requireBuiltin := func(value *entity.DeviceSettings) {
		t.Helper()
		require.Len(t, value.BuiltinReadParameters, len(builtin))
		for at := range builtin {
			require.True(t, proto.Equal(builtin[at], value.BuiltinReadParameters[at]))
		}
	}
	current, err := module.Device.Current(ctx)
	require.NoError(t, err)
	requireBuiltin(current)

	echoed := &entity.DeviceSettings{BuiltinReadParameters: []*entity.TapeReadParameters{{SourceReference: "edited"}}}
	saved, err := module.Device.Save(ctx, echoed)
	require.NoError(t, err)
	requireBuiltin(saved)
	require.Len(t, echoed.BuiltinReadParameters, 1, "the caller's value is not modified")
	var stored row
	require.NoError(t, module.db.Where(&row{Key: "devices"}).First(&stored).Error)
	require.NotContains(t, string(stored.Value), "edited")
	require.NotContains(t, string(stored.Value), TapeBuiltinSourceReference)
}

func TestDeviceGroupReplaceReadParameters(t *testing.T) {
	// A set replaces the same density of one device, or is added, and keeps every other setting.
	module := testModule(t)
	ctx := context.Background()
	set := func(source string, density uint32) *entity.TapeReadParameters {
		return &entity.TapeReadParameters{AppliesTo: &entity.TapeReadApplicability{DensityCode: proto.Uint32(density)}, SourceReference: source}
	}
	_, err := module.Device.Save(ctx, &entity.DeviceSettings{Devices: []*entity.DeviceConfig{
		{Device: "/dev/other", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{ReadParameters: []*entity.TapeReadParameters{set("other", 0x58)}}}},
		{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{DefaultFormat: proto.String(entity.TapeFormatLTFSV1), ReadParameters: []*entity.TapeReadParameters{set("old", 0x58)}}}},
	}})
	require.NoError(t, err)
	require.NoError(t, module.Device.ReplaceReadParameters(ctx, "/dev/nst0", set("new", 0x58)))
	require.NoError(t, module.Device.ReplaceReadParameters(ctx, "/dev/nst0", set("added", 0x5a)))
	require.NoError(t, module.Device.ReplaceReadParameters(ctx, "/dev/nst1", set("fresh", 0x58)))
	value, err := module.Device.Current(ctx)
	require.NoError(t, err)
	require.Len(t, value.Devices, 3)
	require.Equal(t, "other", value.Devices[0].GetTape().ReadParameters[0].SourceReference)
	tape := value.Devices[1].GetTape()
	require.Equal(t, entity.TapeFormatLTFSV1, tape.GetDefaultFormat())
	require.Len(t, tape.ReadParameters, 2)
	require.Equal(t, "new", tape.ReadParameters[0].SourceReference)
	require.Equal(t, "added", tape.ReadParameters[1].SourceReference)
	require.Equal(t, "/dev/nst1", value.Devices[2].Device)
	require.Equal(t, "fresh", value.Devices[2].GetTape().ReadParameters[0].SourceReference)
}
