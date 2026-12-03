package scan

import (
	"context"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestScanCreateRejectsMissingInput(t *testing.T) {
	for _, test := range []struct {
		name    string
		request *entity.CreateScanJobRequest
	}{
		{name: "request"},
		{name: "specification", request: &entity.CreateScanJobRequest{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Malformed requests must fail before touching an Executor or creating a Job.
			require.NotPanics(t, func() {
				reply, err := (&service{}).Create(context.Background(), test.request)
				require.ErrorContains(t, err, "missing")
				require.Nil(t, reply)
			})
		})
	}
}

func scanLocationSelections(id int64, paths ...string) []*entity.FileSelection {
	if len(paths) == 0 {
		paths = []string{""}
	}
	selections := make([]*entity.FileSelection, 0, len(paths))
	for _, path := range paths {
		selections = append(selections, &entity.FileSelection{Target: &entity.FileSelection_Location{Location: &entity.LocationSelection{LocationId: id, Path: path}}, Scope: entity.FileScope_FILE_SCOPE_ALL})
	}
	return selections
}

func tapeDevice() *entity.ReadMediaTarget {
	return &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0"}
}

func TestScanSelectionAndPolicyValidation(t *testing.T) {
	const uuid = "11111111-1111-1111-1111-111111111111"
	location := func(path string) *entity.FileSelection {
		return &entity.FileSelection{Target: &entity.FileSelection_Location{Location: &entity.LocationSelection{LocationId: 1, Path: path}}}
	}
	for _, test := range []struct {
		name string
		spec *entity.ScanJobSpec
		bad  bool
	}{
		{name: "whole Location", spec: &entity.ScanJobSpec{Selections: scanLocationSelections(1)}},
		{name: "selected root", spec: &entity.ScanJobSpec{Selections: []*entity.FileSelection{location("")}}},
		{name: "relative file", spec: &entity.ScanJobSpec{Selections: []*entity.FileSelection{location("folder/file")}}},
		{name: "mixed sources", spec: &entity.ScanJobSpec{Selections: scanLocationSelections(1), Target: tapeDevice()}, bad: true},
		{name: "no source", spec: &entity.ScanJobSpec{}, bad: true},
		{name: "Volume cached", spec: volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_KNOWN_ONLY)},
		{name: "Volume read", spec: volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ)},
		{name: "Volume default policy", spec: volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_UNSPECIFIED)},
		{name: "Tape reads every file", spec: &entity.ScanJobSpec{Target: tapeDevice()}},
		{name: "Tape takes no signature policy", spec: &entity.ScanJobSpec{Target: tapeDevice(), SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING}, bad: true},
		{name: "Disc takes no signature policy", spec: &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_DISC, Device: "/dev/sr0"},
			SignaturePolicy: entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FORCE_READ}, bad: true},
		{name: "Media takes no result policy", spec: &entity.ScanJobSpec{Target: tapeDevice(), ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY}, bad: true},
		{name: "invalid policy", spec: &entity.ScanJobSpec{Selections: scanLocationSelections(1), SignaturePolicy: -1}, bad: true},
		// The values a Tape without a record is read with are checked as far as they are given.
		{name: "LTFS without a record", spec: unrecordedTapeSpec(entity.TapeFormatLTFSV1, nil, nil)},
		{name: "LTFS with a key", spec: unrecordedTapeSpec(entity.TapeFormatLTFSV1, nil, proto.String(testTapeKey))},
		{name: "tar with its record policy and key", spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1, testTarOptions(), proto.String(testTapeKey))},
		{name: "tar whose key is given later", spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1, testTarOptions(), nil)},
		{name: "tar without its record size", spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1,
			&entity.TarFormat{RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum()}, proto.String(testTapeKey)), bad: true},
		{name: "tar with an unaligned record size", spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1,
			&entity.TarFormat{RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED.Enum(), RecordBytes: proto.Uint32(1000)}, nil), bad: true},
		{name: "tar without its record options", spec: unrecordedTapeSpec(entity.TapeFormatTarPAXV1, nil, nil), bad: true},
		{name: "a malformed key", spec: unrecordedTapeSpec(entity.TapeFormatLTFSV1, nil, proto.String("v1:abc")), bad: true},
		{name: "a key without a format", spec: &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0",
			Profile: &entity.MediaProfile{Kind: &entity.MediaProfile_Tape{Tape: &entity.TapeProfile{EncryptionKey: testTapeKey}}}}}, bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateSpec(test.spec)
			if test.bad {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// testTapeKey is a well-formed Tape key of the retained representation.
var testTapeKey = "v1:" + strings.Repeat("0f", 32)

func testTarOptions() *entity.TarFormat {
	return &entity.TarFormat{RecordMode: entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE.Enum(), RecordBytes: proto.Uint32(262144)}
}

// unrecordedTapeSpec is a Media Scan of a Tape drive with the values of a Tape without a record.
func unrecordedTapeSpec(format string, options *entity.TarFormat, key *string) *entity.ScanJobSpec {
	var tar *entity.TarFormat
	if format == entity.TapeFormatTarPAXV1 {
		if tar = options; tar == nil {
			tar = &entity.TarFormat{}
		}
	}
	var value string
	if key != nil {
		value = *key
	}
	return &entity.ScanJobSpec{Target: &entity.ReadMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: "/dev/nst0",
		Profile: entity.NewTapeProfile(tar, value)}}
}
