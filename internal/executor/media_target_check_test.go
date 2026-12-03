package executor

import (
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestCheckWriteTargetRefusesWhatNeedsNoDeviceOrRecord(t *testing.T) {
	format, appendMode := entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND
	tarProfile := func(mode entity.TapeRecordMode, bytes *uint32) *entity.MediaProfile {
		return entity.NewTapeProfile(&entity.TarFormat{RecordMode: mode.Enum(), RecordBytes: bytes}, "")
	}
	tapeFormat := func() *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Mode: format, Identity: "abc001", Name: "Tape",
			Profile: tarProfile(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, proto.Uint32(524288)), Compression: offCompression(),
		}
	}
	tapeAppend := func() *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0", Mode: appendMode, Identity: "ABC001", Compression: offCompression()}
	}
	volume := func() *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: "/dev/disk/by-id/ata-X", Mode: appendMode, Compression: offCompression()}
	}
	disc := func() *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "/dev/sr0", Mode: format, ReadBack: proto.Bool(true), Compression: offCompression()}
	}

	for _, test := range []struct {
		name   string
		target func() *entity.ArchiveMediaTarget
		change func(*entity.ArchiveMediaTarget)
		err    string // empty: accepted
	}{
		{name: "Tape FORMAT", target: tapeFormat},
		{name: "Tape APPEND", target: tapeAppend},
		{name: "Volume APPEND", target: volume},
		{name: "Volume APPEND with identity, name and group", target: volume, change: func(t *entity.ArchiveMediaTarget) {
			t.Identity, t.Name, t.ScriptGroup = "1234", "Disk", "ext4"
		}},
		{name: "Volume FORMAT with name and group", target: volume, change: func(t *entity.ArchiveMediaTarget) {
			t.Mode, t.Name, t.ScriptGroup = format, "Photos", "ext4"
		}},
		{name: "Volume FORMAT with neither name nor group", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.Mode = format }},
		{name: "Disc burn", target: disc},
		{name: "Tape LTFS FORMAT", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Profile = entity.NewTapeProfile(nil, "") }, err: ""},

		{name: "no target", target: func() *entity.ArchiveMediaTarget { return nil }, err: "target is missing"},
		{name: "empty device", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Device = " " }, err: "device is empty"},
		{name: "no mode", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Mode = 0 }, err: "FORMAT or APPEND"},
		{name: "no compression", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.Compression = nil }, err: "compression"},
		{name: "unsupported kind", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.Kind = 0 }, err: "unsupported"},
		{name: "script group on a Tape", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "script group on a Disc", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "read_back on a Tape", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.ReadBack = proto.Bool(true) }, err: "read_back"},
		{name: "read_back on a Volume", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.ReadBack = proto.Bool(false) }, err: "read_back"},

		{name: "Tape barcode of the wrong length", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Identity = "ABC" }, err: "6 characters"},
		{name: "Tape APPEND without a barcode", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.Identity = "" }, err: "6 characters"},
		{name: "Tape FORMAT without a format", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Profile = nil }, err: "requires a Tape format"},
		{name: "tar FORMAT without record bytes", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) {
			t.Profile = tarProfile(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, nil)
		}, err: "record mode and record bytes"},
		{name: "tar FORMAT without a record mode", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) {
			t.Profile = tarProfile(entity.TapeRecordMode_TAPE_RECORD_MODE_UNSPECIFIED, proto.Uint32(4096))
		}, err: "record mode must be FIXED or VARIABLE"},
		{name: "tar FORMAT with an invalid record size", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) {
			t.Profile = tarProfile(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, proto.Uint32(1))
		}, err: "record"},
		{name: "a key in the Tape profile", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Profile.GetTape().EncryptionKey = "secret" }, err: "no encryption key"},
		{name: "a non-Tape profile on a Tape", target: tapeFormat, change: func(t *entity.ArchiveMediaTarget) { t.Profile = entity.NewVolumeProfile("SN", false) }, err: "must be a Tape profile"},
		{name: "a non-Tape profile on a Tape APPEND", target: tapeAppend, change: func(t *entity.ArchiveMediaTarget) { t.Profile = entity.NewDiscProfile("L") }, err: "must be a Tape profile"},

		{name: "Volume FORMAT with an identity", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.Mode, t.Identity = format, "1234" }, err: "takes no identity"},
		{name: "Volume FORMAT without compression", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.Mode, t.Compression = format, nil }, err: "compression"},
		{name: "Volume profile", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.Profile = entity.NewVolumeProfile("SN", false) }, err: "takes no profile"},
		{name: "Volume name that is no path component", target: volume, change: func(t *entity.ArchiveMediaTarget) { t.Name = "a/b" }, err: "invalid Volume name"},

		{name: "Disc APPEND", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.Mode = appendMode }, err: "always burned new"},
		{name: "Disc identity", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.Identity = "x" }, err: "no identity"},
		{name: "Disc profile", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.Profile = entity.NewDiscProfile("L") }, err: "takes no profile"},
		{name: "Disc without read_back", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.ReadBack = nil }, err: "requires read_back"},
		{name: "Disc name that is no label", target: disc, change: func(t *entity.ArchiveMediaTarget) { t.Name = strings.Repeat("x", 100) }, err: "name is invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := test.target()
			if test.change != nil {
				test.change(target)
			}
			_, err := CheckWriteTarget(target)
			if test.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidRequest)
			require.ErrorContains(t, err, test.err)
		})
	}
}

func TestCheckReadTargetRefusesWhatNeedsNoDeviceOrRecord(t *testing.T) {
	read := func(kind entity.MediaKind) func() *entity.ReadMediaTarget {
		return func() *entity.ReadMediaTarget { return &entity.ReadMediaTarget{Kind: kind, Device: "/dev/x"} }
	}
	tape, volume, disc := read(entity.MediaKind_MEDIA_KIND_TAPE), read(entity.MediaKind_MEDIA_KIND_VOLUME), read(entity.MediaKind_MEDIA_KIND_DISC)

	for _, test := range []struct {
		name   string
		scan   bool
		target func() *entity.ReadMediaTarget
		change func(*entity.ReadMediaTarget)
		err    string // empty: accepted
	}{
		{name: "Restore Tape", target: tape},
		{name: "Restore Volume with a group", target: volume, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }},
		{name: "Restore Disc", target: disc},
		{name: "Scan Tape with a Tape profile", scan: true, target: tape, change: func(t *entity.ReadMediaTarget) { t.Profile = entity.NewTapeProfile(nil, "") }},
		{name: "Scan Volume with a group", scan: true, target: volume, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }},
		{name: "Scan Disc", scan: true, target: disc},

		{name: "no target", target: func() *entity.ReadMediaTarget { return nil }, err: "target is missing"},
		{name: "empty device", target: tape, change: func(t *entity.ReadMediaTarget) { t.Device = "" }, err: "device is empty"},
		{name: "unsupported kind", target: tape, change: func(t *entity.ReadMediaTarget) { t.Kind = 0 }, err: "unsupported"},
		{name: "client expected Media ID", target: tape, change: func(t *entity.ReadMediaTarget) { t.ExpectedMediaId = 1 }, err: "no expected Media"},
		{name: "client expected identity", scan: true, target: tape, change: func(t *entity.ReadMediaTarget) { t.ExpectedIdentity = "ABC001" }, err: "no expected Media"},
		{name: "client expected profile", target: volume, change: func(t *entity.ReadMediaTarget) { t.ExpectedProfile = entity.NewVolumeProfile("SN", false) }, err: "no expected Media"},
		{name: "Restore script group on a Tape", target: tape, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "Restore script group on a Disc", target: disc, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "Scan script group on a Tape", scan: true, target: tape, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "Scan script group on a Disc", scan: true, target: disc, change: func(t *entity.ReadMediaTarget) { t.ScriptGroup = "ext4" }, err: "Script group"},
		{name: "Restore profile", target: tape, change: func(t *entity.ReadMediaTarget) { t.Profile = entity.NewTapeProfile(nil, "") }, err: "takes no profile"},
		{name: "Scan Volume profile", scan: true, target: volume, change: func(t *entity.ReadMediaTarget) { t.Profile = entity.NewTapeProfile(nil, "") }, err: "only a Tape takes a profile"},
		{name: "Scan Disc profile", scan: true, target: disc, change: func(t *entity.ReadMediaTarget) { t.Profile = entity.NewDiscProfile("L") }, err: "only a Tape takes a profile"},
		{name: "Scan Tape with a non-Tape profile", scan: true, target: tape, change: func(t *entity.ReadMediaTarget) { t.Profile = entity.NewVolumeProfile("SN", false) }, err: "Tape profile"},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := test.target()
			if test.change != nil {
				test.change(target)
			}
			_, err := CheckReadTarget(target, test.scan)
			if test.err == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidRequest)
			require.ErrorContains(t, err, test.err)
		})
	}
}
