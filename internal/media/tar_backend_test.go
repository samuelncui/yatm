package media

import (
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestAdmitTarWrite(t *testing.T) {
	key := "v1:" + strings.Repeat("0", 64)
	registered := func(key string) *Descriptor {
		return &Descriptor{ID: 1, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), key)}
	}
	appended := func(profile *entity.MediaProfile) *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Device: "/dev/nst0", Identity: "abc001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND, Profile: profile}
	}

	// APPEND runs with the registered options, whether the request restates them or not.
	resolved, err := AdmitTarWrite(appended(nil), registered(key))
	require.NoError(t, err)
	require.Equal(t, "ABC001", resolved.Identity)
	require.EqualValues(t, 4096, resolved.GetProfile().GetTape().GetTar().GetRecordBytes())
	require.Empty(t, resolved.GetProfile().GetTape().GetEncryptionKey(), "the request carries no key")
	_, err = AdmitTarWrite(appended(entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")), registered(key))
	require.NoError(t, err)

	// Options that differ from the immutable profile, an undecodable key and a missing record refuse.
	_, err = AdmitTarWrite(appended(entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 8192), "")), registered(key))
	require.ErrorContains(t, err, "APPEND options differ")
	_, err = AdmitTarWrite(appended(nil), registered("not-a-key"))
	require.Error(t, err)
	_, err = AdmitTarWrite(appended(nil), nil)
	require.ErrorContains(t, err, "APPEND requires available registered Tape Media")

	// FORMAT keeps the values the request chose and requires an unregistered barcode.
	format := &entity.ArchiveMediaTarget{Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
		Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED, 65536), "")}
	resolved, err = AdmitTarWrite(format, nil)
	require.NoError(t, err)
	require.True(t, proto.Equal(format, resolved))
	_, err = AdmitTarWrite(format, registered(key))
	require.ErrorContains(t, err, "Tape already exists in the Library")
}

func TestTarDescribeRequiresTheRecordPolicyAndKey(t *testing.T) {
	backend := &tarBackend{}
	identified := &device.Identification{}
	key := "v1:" + strings.Repeat("0", 64)
	described, err := backend.Describe(identified, entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), key))
	require.NoError(t, err)
	require.Equal(t, entity.TapeFormatTarPAXV1, described.GetTape().FormatName())
	require.Equal(t, key, described.GetTape().GetEncryptionKey())
	_, err = backend.Describe(identified, entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), ""))
	require.ErrorContains(t, err, "with its key")
}

func TestCheckTarReadProfileRequiresValidProfileAndKey(t *testing.T) {
	key := "v1:" + strings.Repeat("0", 64)
	require.NoError(t, checkTarReadProfile(entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), key)))
	require.Error(t, checkTarReadProfile(entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")))
	require.Error(t, checkTarReadProfile(entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 1000), key)))
}
