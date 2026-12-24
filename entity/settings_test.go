package entity

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestMergeTarFormatLayersOverTheBuiltInPolicy(t *testing.T) {
	fixed := TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum()
	saved := &TarFormat{RecordMode: fixed, RecordBytes: proto.Uint32(1 << 20)}
	flagged := &TarFormat{RecordBytes: proto.Uint32(262144)}

	require.True(t, proto.Equal(TapeDefaultTarFormat(), MergeTarFormat()))
	require.True(t, proto.Equal(TapeDefaultTarFormat(), MergeTarFormat(nil, &TarFormat{})))
	require.True(t, proto.Equal(saved, MergeTarFormat(saved)))
	require.True(t, proto.Equal(&TarFormat{RecordMode: fixed, RecordBytes: proto.Uint32(262144)}, MergeTarFormat(saved, flagged)))

	// A merge neither mutates its levels nor shares their storage with the result.
	merged := MergeTarFormat(saved, flagged)
	*merged.RecordBytes = 4096
	require.EqualValues(t, 1<<20, saved.GetRecordBytes())
	require.EqualValues(t, 262144, flagged.GetRecordBytes())
}

func TestDiscReadBackIsOnUnlessTheDeviceTurnsItOff(t *testing.T) {
	value := &DeviceSettings{Devices: []*DeviceConfig{
		{Device: "/dev/sr0", Options: &DeviceConfig_Disc{Disc: &DiscDeviceSettings{ReadBack: proto.Bool(false)}}},
		{Device: "/dev/sr1", Options: &DeviceConfig_Disc{Disc: &DiscDeviceSettings{}}},
	}}
	require.False(t, DiscReadBack(value, "/dev/sr0"))
	require.True(t, DiscReadBack(value, "/dev/sr1"))
	require.True(t, DiscReadBack(value, "/dev/sr9"))
	require.True(t, DiscReadBack(nil, "/dev/sr0"))
}

func TestMergeCompressionOptionsLayersOverTheBuiltIn(t *testing.T) {
	builtin := &CompressionOptions{
		Enabled: proto.Bool(false), Algorithm: proto.String("zstd"),
		Level: CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(8), FrameSizeMib: proto.Uint32(16),
	}
	device := &CompressionOptions{Enabled: proto.Bool(true), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(4)}

	require.True(t, proto.Equal(builtin, MergeCompressionOptions(builtin, nil, &CompressionOptions{})))
	merged := MergeCompressionOptions(builtin, device)
	require.True(t, proto.Equal(&CompressionOptions{
		Enabled: proto.Bool(true), Algorithm: proto.String("zstd"),
		Level: CompressionLevel_COMPRESSION_LEVEL_DEFAULT.Enum(), Workers: proto.Uint32(2), FrameSizeMib: proto.Uint32(4),
	}, merged))
	require.True(t, proto.Equal(&CompressionOptions{}, MergeCompressionOptions()))

	// A merge neither mutates its levels nor shares their storage with the result.
	*merged.Workers = 64
	require.EqualValues(t, 2, device.GetWorkers())
	require.EqualValues(t, 8, builtin.GetWorkers())
	*merged.FrameSizeMib = 128
	require.EqualValues(t, 4, device.GetFrameSizeMib())
}
