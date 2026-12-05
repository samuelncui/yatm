package media

import (
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestTapeWriteIdentityAcceptsAnUnlabelledCartridgeOnlyForFormat(t *testing.T) {
	format := &entity.ArchiveMediaTarget{Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT}
	appended := &entity.ArchiveMediaTarget{Identity: "ABC001", Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND}
	unlabelled := &device.Identification{}
	matching := &device.Identification{Identity: "ABC001"}
	other := &device.Identification{Identity: "ABC002"}

	require.NoError(t, checkTapeWriteIdentity(unlabelled, format))
	require.NoError(t, checkTapeWriteIdentity(matching, format))
	require.ErrorContains(t, checkTapeWriteIdentity(other, format), "not the expected Media")
	require.ErrorContains(t, checkTapeWriteIdentity(unlabelled, appended), "reports no identity")
	require.NoError(t, checkTapeWriteIdentity(matching, appended))
}

func TestAdmitTapeWrite(t *testing.T) {
	registered := &Descriptor{ID: 1, Identity: "ABC001", Profile: entity.NewTapeProfile(nil, "")}
	target := func(mode entity.ArchiveWriteMode, profile *entity.MediaProfile) *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{Device: "/dev/nst0", Identity: " abc001 ", Mode: mode, Profile: profile}
	}
	format, appended := entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND

	// FORMAT takes an unregistered barcode and normalizes it.
	resolved, err := AdmitTapeWrite(target(format, nil), nil)
	require.NoError(t, err)
	require.Equal(t, "ABC001", resolved.Identity)
	_, err = AdmitTapeWrite(target(format, nil), registered)
	require.ErrorContains(t, err, "Tape already exists in the Library")

	// APPEND needs the registered Media, and a given format must be its format.
	_, err = AdmitTapeWrite(target(appended, nil), nil)
	require.ErrorContains(t, err, "APPEND requires available registered Tape Media")
	_, err = AdmitTapeWrite(target(appended, nil), registered)
	require.NoError(t, err)
	tar := entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")
	_, err = AdmitTapeWrite(target(appended, tar), registered)
	require.ErrorContains(t, err, "APPEND format differs")

	_, err = AdmitTapeWrite(&entity.ArchiveMediaTarget{Identity: "bad"}, nil)
	require.Error(t, err)
	_, err = AdmitTapeWrite(&entity.ArchiveMediaTarget{Identity: "ABC001"}, nil)
	require.ErrorContains(t, err, "mode is unsupported")
}

func TestNewTapeDescriptorNamesTheTapeAfterItsBarcodeWithoutAName(t *testing.T) {
	target := &entity.ArchiveMediaTarget{Identity: "ABC001"}
	identified := &device.Identification{CapacityBytes: 1 << 40}

	created := newTapeDescriptor(target, identified, nil, "v1:key")
	require.Equal(t, "ABC001", created.Name)
	require.EqualValues(t, 1<<40, created.CapacityBytes)
	require.Equal(t, entity.TapeFormatLTFSV1, created.Profile.GetTape().FormatName())
	require.Equal(t, "v1:key", created.Profile.GetTape().EncryptionKey)

	target.Name = "Archive 1"
	format := entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096)
	created = newTapeDescriptor(target, identified, format, "")
	require.Equal(t, "Archive 1", created.Name)
	require.Equal(t, entity.TapeFormatTarPAXV1, created.Profile.GetTape().FormatName())
}

func TestNewTapeDescriptorPrefersTheGivenNameThenReadinfosSuggestionThenTheBarcode(t *testing.T) {
	target := &entity.ArchiveMediaTarget{Identity: "ABC001"}

	// readinfo suggested a name: it wins over the barcode.
	suggested := &device.Identification{Name: "LTO-8 SN 12345"}
	created := newTapeDescriptor(target, suggested, nil, "")
	require.Equal(t, "LTO-8 SN 12345", created.Name)

	// A given name wins over readinfo's suggestion.
	target.Name = "Chosen"
	created = newTapeDescriptor(target, suggested, nil, "")
	require.Equal(t, "Chosen", created.Name)

	// No suggestion and no given name falls back to the barcode.
	target.Name = ""
	created = newTapeDescriptor(target, &device.Identification{}, nil, "")
	require.Equal(t, "ABC001", created.Name)
}

func TestPreparedReadSettlesThePublishedRecord(t *testing.T) {
	var published *entity.TapePreparedRead
	var settledAt int64
	var settledOrder entity.TapeReadOrder
	attempt := &Attempt{
		JobID: 7, Logger: logrus.New(),
		PreparedRead: func(device string, value *entity.TapePreparedRead) {
			require.Equal(t, "/dev/nst0", device)
			published = value
		},
		PreparedReadPlanned: func(_ string, preparedAt int64, order entity.TapeReadOrder, _ string) {
			settledAt, settledOrder = preparedAt, order
		},
	}
	record := newPreparedRead(attempt, "/dev/nst0", &Descriptor{ID: 3, Identity: "ABC001"}, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, "coverage")
	record.publish(t.Context(), "read order", "reason")
	require.EqualValues(t, 7, published.JobId)
	require.EqualValues(t, 3, published.MediaId)

	record.planned(entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, "planned")
	require.Equal(t, published.PreparedAtNs, settledAt)
	require.Equal(t, entity.TapeReadOrder_TAPE_READ_ORDER_AUTO, settledOrder)

}
