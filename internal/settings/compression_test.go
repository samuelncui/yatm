package settings

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func extensions(values ...string) *entity.ExtensionList {
	return &entity.ExtensionList{Extensions: values}
}

func TestCompressionGroupAttachesAndStripsBuiltin(t *testing.T) {
	ctx, module := context.Background(), testModule(t)
	value, err := module.Compression.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, compression.BuiltinExclusions(), value.BuiltinExcludedExtensions)
	require.Nil(t, value.ExcludedExtensions)
	require.Nil(t, value.OnlyExtensions)

	// Update ignores the built-in list, stores extensions lowercase and keeps an empty list set.
	saved, err := module.Compression.Save(ctx, &entity.CompressionSettings{
		ExcludedExtensions:        extensions("JPG", "Log"),
		OnlyExtensions:            extensions(),
		BuiltinExcludedExtensions: []string{"edited"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"jpg", "log"}, saved.ExcludedExtensions.Extensions)
	require.NotNil(t, saved.OnlyExtensions)
	require.Equal(t, compression.BuiltinExclusions(), saved.BuiltinExcludedExtensions)
	var stored row
	require.NoError(t, module.db.Where(&row{Key: "compression"}).First(&stored).Error)
	require.NotContains(t, string(stored.Value), "edited")

	read, err := module.Compression.Read(ctx)
	require.NoError(t, err)
	require.True(t, read.Present)
	require.Equal(t, []string{"jpg", "log"}, read.Value.ExcludedExtensions.Extensions)
	require.NotNil(t, read.Value.OnlyExtensions)
}

func TestValidateCompression(t *testing.T) {
	for name, value := range map[string]*entity.CompressionSettings{
		"empty":          {ExcludedExtensions: extensions("")},
		"dot":            {OnlyExtensions: extensions("tar.gz")},
		"slash":          {ExcludedExtensions: extensions("a/b")},
		"nul":            {ExcludedExtensions: extensions("a\x00")},
		"whitespace":     {ExcludedExtensions: extensions("a b")},
		"tab":            {ExcludedExtensions: extensions("a\t")},
		"long":           {ExcludedExtensions: extensions(strings.Repeat("a", 256))},
		"case duplicate": {ExcludedExtensions: extensions("jpg", "JPG")},
		"only duplicate": {OnlyExtensions: extensions("txt", "txt")},
	} {
		require.Error(t, ValidateCompression(value), name)
	}
	require.NoError(t, ValidateCompression(&entity.CompressionSettings{
		ExcludedExtensions: extensions("jpg", strings.Repeat("a", 255)),
		OnlyExtensions:     extensions("jpg"),
	}))
	_, err := testModule(t).Compression.Save(context.Background(), &entity.CompressionSettings{ExcludedExtensions: extensions("a.b")})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestEffectiveExtensions(t *testing.T) {
	excluded, only := EffectiveExtensions(&entity.CompressionSettings{})
	require.Equal(t, compression.BuiltinExclusions(), excluded)
	require.Empty(t, only)

	excluded, only = EffectiveExtensions(&entity.CompressionSettings{ExcludedExtensions: extensions(), OnlyExtensions: extensions("txt")})
	require.Empty(t, excluded)
	require.Equal(t, []string{"txt"}, only)
}

func TestBuiltinCompressionHasEveryFieldSet(t *testing.T) {
	builtin := BuiltinCompression()
	require.False(t, builtin.GetEnabled())
	require.NotNil(t, builtin.Enabled)
	require.Equal(t, "zstd", builtin.GetAlgorithm())
	require.Equal(t, entity.CompressionLevel_COMPRESSION_LEVEL_DEFAULT, builtin.GetLevel())
	require.Equal(t, uint32(min(max(runtime.GOMAXPROCS(0), 1), 256)), builtin.GetWorkers())
	require.EqualValues(t, 16, builtin.GetFrameSizeMib())
	require.NoError(t, ValidateCompressionOptions(builtin))
}

func TestValidateDeviceCompression(t *testing.T) {
	device := func(options *entity.CompressionOptions) *entity.DeviceSettings {
		return &entity.DeviceSettings{Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{Compression: options}}}}}
	}
	require.NoError(t, ValidateDevice(device(&entity.CompressionOptions{})))
	require.NoError(t, ValidateDevice(device(&entity.CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("lz4"),
		Level: entity.CompressionLevel_COMPRESSION_LEVEL_BEST.Enum(), Workers: proto.Uint32(256), FrameSizeMib: proto.Uint32(128),
	})))
	for name, options := range map[string]*entity.CompressionOptions{
		"empty algorithm":   {Algorithm: proto.String("")},
		"unknown algorithm": {Algorithm: proto.String("ZSTD")},
		"unspecified level": {Level: entity.CompressionLevel_COMPRESSION_LEVEL_UNSPECIFIED.Enum()},
		"zero workers":      {Workers: proto.Uint32(0)},
		"too many workers":  {Workers: proto.Uint32(257)},
		"zero frame size":   {FrameSizeMib: proto.Uint32(0)},
		"large frame size":  {FrameSizeMib: proto.Uint32(129)},
	} {
		require.ErrorContains(t, ValidateDevice(device(options)), "Device compression is invalid", name)
	}
}

func TestDeviceGroupOwnsBuiltinCompression(t *testing.T) {
	ctx, module := context.Background(), testModule(t)
	current, err := module.Device.Current(ctx)
	require.NoError(t, err)
	require.True(t, proto.Equal(BuiltinCompression(), current.BuiltinCompression))

	// Update ignores a supplied built-in value and stores only the device's own fields.
	saved, err := module.Device.Save(ctx, &entity.DeviceSettings{
		BuiltinCompression: &entity.CompressionOptions{Workers: proto.Uint32(99)},
		Devices: []*entity.DeviceConfig{{Device: "/dev/nst0", Options: &entity.DeviceConfig_Tape{Tape: &entity.TapeDeviceSettings{
			Compression: &entity.CompressionOptions{Enabled: proto.Bool(true)},
		}}}},
	})
	require.NoError(t, err)
	require.True(t, proto.Equal(BuiltinCompression(), saved.BuiltinCompression))
	require.True(t, saved.Devices[0].GetTape().Compression.GetEnabled())
	require.Nil(t, saved.Devices[0].GetTape().Compression.Workers)
	var stored row
	require.NoError(t, module.db.Where(&row{Key: "devices"}).First(&stored).Error)
	require.NotContains(t, string(stored.Value), "99")
}
