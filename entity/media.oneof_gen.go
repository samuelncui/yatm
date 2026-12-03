package entity

type OneofMediaProfile interface {
	isOneofMediaProfile()
}

func (x *DiscProfile) isOneofMediaProfile() {}

func (x *TapeProfile) isOneofMediaProfile() {}

func (x *VolumeProfile) isOneofMediaProfile() {}

func (x *MediaProfile) Unpack() OneofMediaProfile {
	switch param := x.Kind.(type) {
	case *MediaProfile_Disc:
		return param.Disc
	case *MediaProfile_Tape:
		return param.Tape
	case *MediaProfile_Volume:
		return param.Volume
	default:
		return nil
	}
}

func (p *DiscProfile) Pack() *MediaProfile {
	return &MediaProfile{
		Kind: &MediaProfile_Disc{
			Disc: p,
		},
	}
}

func (p *DiscProfile) ToOneof() OneofMediaProfile {
	return p
}

func (p *TapeProfile) Pack() *MediaProfile {
	return &MediaProfile{
		Kind: &MediaProfile_Tape{
			Tape: p,
		},
	}
}

func (p *TapeProfile) ToOneof() OneofMediaProfile {
	return p
}

func (p *VolumeProfile) Pack() *MediaProfile {
	return &MediaProfile{
		Kind: &MediaProfile_Volume{
			Volume: p,
		},
	}
}

func (p *VolumeProfile) ToOneof() OneofMediaProfile {
	return p
}

type OneofTapeProfile interface {
	isOneofTapeProfile()
}

func (x *LtfsFormat) isOneofTapeProfile() {}

func (x *TarFormat) isOneofTapeProfile() {}

func (x *TapeProfile) Unpack() OneofTapeProfile {
	switch param := x.Format.(type) {
	case *TapeProfile_Ltfs:
		return param.Ltfs
	case *TapeProfile_Tar:
		return param.Tar
	default:
		return nil
	}
}

func (p *LtfsFormat) Pack() *TapeProfile {
	return &TapeProfile{
		Format: &TapeProfile_Ltfs{
			Ltfs: p,
		},
	}
}

func (p *LtfsFormat) ToOneof() OneofTapeProfile {
	return p
}

func (p *TarFormat) Pack() *TapeProfile {
	return &TapeProfile{
		Format: &TapeProfile_Tar{
			Tar: p,
		},
	}
}

func (p *TarFormat) ToOneof() OneofTapeProfile {
	return p
}
