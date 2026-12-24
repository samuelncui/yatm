package entity

import (
	"database/sql/driver"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func (x *PreviewSettings) Scan(src any) error           { return Scan(x, src) }
func (x *PreviewSettings) Value() (driver.Value, error) { return Value(x) }

func (x *PreviewJobSettings) Scan(src any) error           { return Scan(x, src) }
func (x *PreviewJobSettings) Value() (driver.Value, error) { return Value(x) }

// Persisted Settings use the protobuf JSON shape for nested generator oneofs.
func (x *PreviewSettings) MarshalJSON() ([]byte, error)    { return protojson.Marshal(x) }
func (x *PreviewSettings) UnmarshalJSON(data []byte) error { return protojson.Unmarshal(data, x) }

// TapeDefaults returns an isolated preference for one deployment-configured spelling.
func TapeDefaults(value *DeviceSettings, device string) *TapeDeviceSettings {
	for _, config := range value.GetDevices() {
		if config.GetDevice() == device && config.GetTape() != nil {
			return proto.Clone(config.GetTape()).(*TapeDeviceSettings)
		}
	}
	return &TapeDeviceSettings{}
}

// TapeDefaultTarFormat returns the tar record policy used when no level sets one: variable
// 512 KiB records.
func TapeDefaultTarFormat() *TarFormat {
	return &TarFormat{RecordMode: TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(512 << 10)}
}

// MergeTarFormat layers tar record policies over the built-in one; a later level's set field
// wins and nil levels are skipped.
func MergeTarFormat(levels ...*TarFormat) *TarFormat {
	resolved := TapeDefaultTarFormat()
	for _, level := range levels {
		if level == nil {
			continue
		}
		if level.RecordMode != nil {
			resolved.RecordMode = level.GetRecordMode().Enum()
		}
		if level.RecordBytes != nil {
			resolved.RecordBytes = proto.Uint32(level.GetRecordBytes())
		}
	}
	return resolved
}

// MergeCompressionOptions layers Compression choices; a later level's set field wins and nil levels
// are skipped. Layering a device's choice over the built-in one gives a complete choice.
func MergeCompressionOptions(levels ...*CompressionOptions) *CompressionOptions {
	resolved := &CompressionOptions{}
	for _, level := range levels {
		if level == nil {
			continue
		}
		if level.Enabled != nil {
			resolved.Enabled = proto.Bool(level.GetEnabled())
		}
		if level.Algorithm != nil {
			resolved.Algorithm = proto.String(level.GetAlgorithm())
		}
		if level.Level != nil {
			resolved.Level = level.GetLevel().Enum()
		}
		if level.Workers != nil {
			resolved.Workers = proto.Uint32(level.GetWorkers())
		}
		if level.FrameSizeMib != nil {
			resolved.FrameSizeMib = proto.Uint32(level.GetFrameSizeMib())
		}
	}
	return resolved
}

// DiscReadBack reports whether a burn in the Disc device reads its files back; it does unless the
// device's settings turn it off.
func DiscReadBack(value *DeviceSettings, device string) bool {
	for _, config := range value.GetDevices() {
		if config.GetDevice() == device && config.GetDisc() != nil {
			return config.GetDisc().ReadBack == nil || config.GetDisc().GetReadBack()
		}
	}
	return true
}

// TapeDefaultFormat resolves the tar default for an unset preference.
func TapeDefaultFormat(value *TapeDeviceSettings) string {
	if value.GetDefaultFormat() == "" {
		return TapeFormatTarPAXV1
	}
	return value.GetDefaultFormat()
}
