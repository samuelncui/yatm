package entity

type OneofDeviceConfig interface {
	isOneofDeviceConfig()
}

func (x *DiscDeviceSettings) isOneofDeviceConfig() {}

func (x *TapeDeviceSettings) isOneofDeviceConfig() {}

func (x *DeviceConfig) Unpack() OneofDeviceConfig {
	switch param := x.Options.(type) {
	case *DeviceConfig_Disc:
		return param.Disc
	case *DeviceConfig_Tape:
		return param.Tape
	default:
		return nil
	}
}

func (p *DiscDeviceSettings) Pack() *DeviceConfig {
	return &DeviceConfig{
		Options: &DeviceConfig_Disc{
			Disc: p,
		},
	}
}

func (p *DiscDeviceSettings) ToOneof() OneofDeviceConfig {
	return p
}

func (p *TapeDeviceSettings) Pack() *DeviceConfig {
	return &DeviceConfig{
		Options: &DeviceConfig_Tape{
			Tape: p,
		},
	}
}

func (p *TapeDeviceSettings) ToOneof() OneofDeviceConfig {
	return p
}

type OneofPreviewGeneratorSettings interface {
	isOneofPreviewGeneratorSettings()
}

func (x *ImagePreviewSettings) isOneofPreviewGeneratorSettings() {}

func (x *VideoPreviewSettings) isOneofPreviewGeneratorSettings() {}

func (x *PreviewGeneratorSettings) Unpack() OneofPreviewGeneratorSettings {
	switch param := x.Options.(type) {
	case *PreviewGeneratorSettings_Image:
		return param.Image
	case *PreviewGeneratorSettings_Video:
		return param.Video
	default:
		return nil
	}
}

func (p *ImagePreviewSettings) Pack() *PreviewGeneratorSettings {
	return &PreviewGeneratorSettings{
		Options: &PreviewGeneratorSettings_Image{
			Image: p,
		},
	}
}

func (p *ImagePreviewSettings) ToOneof() OneofPreviewGeneratorSettings {
	return p
}

func (p *VideoPreviewSettings) Pack() *PreviewGeneratorSettings {
	return &PreviewGeneratorSettings{
		Options: &PreviewGeneratorSettings_Video{
			Video: p,
		},
	}
}

func (p *VideoPreviewSettings) ToOneof() OneofPreviewGeneratorSettings {
	return p
}

type OneofSettingsValue interface {
	isOneofSettingsValue()
}

func (x *CompressionSettings) isOneofSettingsValue() {}

func (x *DeviceSettings) isOneofSettingsValue() {}

func (x *GeneralSettings) isOneofSettingsValue() {}

func (x *JobSettings) isOneofSettingsValue() {}

func (x *LibrarySettings) isOneofSettingsValue() {}

func (x *PreviewSettings) isOneofSettingsValue() {}

func (x *SettingsValue) Unpack() OneofSettingsValue {
	switch param := x.Value.(type) {
	case *SettingsValue_Compression:
		return param.Compression
	case *SettingsValue_Device:
		return param.Device
	case *SettingsValue_General:
		return param.General
	case *SettingsValue_Job:
		return param.Job
	case *SettingsValue_Library:
		return param.Library
	case *SettingsValue_Preview:
		return param.Preview
	default:
		return nil
	}
}

func (p *CompressionSettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_Compression{
			Compression: p,
		},
	}
}

func (p *CompressionSettings) ToOneof() OneofSettingsValue {
	return p
}

func (p *DeviceSettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_Device{
			Device: p,
		},
	}
}

func (p *DeviceSettings) ToOneof() OneofSettingsValue {
	return p
}

func (p *GeneralSettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_General{
			General: p,
		},
	}
}

func (p *GeneralSettings) ToOneof() OneofSettingsValue {
	return p
}

func (p *JobSettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_Job{
			Job: p,
		},
	}
}

func (p *JobSettings) ToOneof() OneofSettingsValue {
	return p
}

func (p *LibrarySettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_Library{
			Library: p,
		},
	}
}

func (p *LibrarySettings) ToOneof() OneofSettingsValue {
	return p
}

func (p *PreviewSettings) Pack() *SettingsValue {
	return &SettingsValue{
		Value: &SettingsValue_Preview{
			Preview: p,
		},
	}
}

func (p *PreviewSettings) ToOneof() OneofSettingsValue {
	return p
}
