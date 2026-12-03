package scan

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/stretchr/testify/require"
)

func testSignature(hash []byte, size int64) []byte {
	signature, err := entity.NewFileSignature(hash, size)
	if err != nil {
		panic(err)
	}
	return signature
}

func TestComparisonReportsAFailedRead(t *testing.T) {
	// A file whose own read failed has no observation to relate to its record, whatever its listed
	// metadata: a Media Scan keeps its finding without a change, while an indexed companion
	// reports the archived content as changed.
	content := sha256.Sum256([]byte("content"))
	expected := &entity.ExpectedFile{SizeBytes: 7, Mode: 0o644, MtimeNs: 1, Signature: testSignature(content[:], 7)}
	observed := func(path string, position int64, finding entity.ScanFinding) *Entry {
		return &Entry{Path: path, ObservedSize: 7, ObservedDetail: &entity.ScanObservedDetail{Mode: 0o644, MtimeNs: 1}, MatchedFinding: finding,
			MatchedDetail: &entity.ScanMatchedDetail{PositionId: position, Prior: &entity.ObservedEntry{SizeBytes: 7, Mode: 0o644, MtimeNs: 1, Signature: expected.Signature}}}
	}
	const uuid = "11111111-1111-1111-1111-111111111111"
	for _, test := range []struct {
		name    string
		config  *Config
		compare func(*runner, context.Context, *Config, *Scope) error
		want    map[string]entity.ScanChange
	}{
		{"media", &Config{Media: &entity.ScanMedia{}, Spec: volumeScanSpec(uuid, entity.ScanSignaturePolicy_SCAN_SIGNATURE_POLICY_FILL_MISSING)},
			(*runner).compareMedia,
			map[string]entity.ScanChange{"unreadable": entity.ScanChange_SCAN_CHANGE_UNSPECIFIED, "missing": entity.ScanChange_SCAN_CHANGE_UNSPECIFIED,
				"stable": entity.ScanChange_SCAN_CHANGE_UNCHANGED, "new": entity.ScanChange_SCAN_CHANGE_UNSPECIFIED}},
		{"companion", &Config{IndexedInput: true, Spec: &entity.ScanJobSpec{ResultPolicy: entity.ScanResultPolicy_SCAN_RESULT_POLICY_REPORT_ONLY}},
			(*runner).compareIndexed,
			map[string]entity.ScanChange{"unreadable": entity.ScanChange_SCAN_CHANGE_CHANGED, "missing": entity.ScanChange_SCAN_CHANGE_CHANGED,
				"stable": entity.ScanChange_SCAN_CHANGE_UNCHANGED, "new": entity.ScanChange_SCAN_CHANGE_CHANGED}},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newProgressRunner(t)
			positions := map[string]int64{"unreadable": 1, "missing": 2, "stable": 3}
			if test.config.Media != nil {
				// The Media comparison relates each entry to the recorded copy of its path.
				ctx := context.Background()
				media, err := r.exe.Lib().CommitMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Name: "Volume",
					Identity: uuid, Profile: entity.NewVolumeProfile("", false)},
					func(_ context.Context, yield func(*library.MediaFile) error) error {
						for _, path := range []string{"missing", "stable", "unreadable"} {
							if err := yield(&library.MediaFile{Path: path, Size: 7, Mode: 0o644, ModTime: time.Unix(0, 1), Hash: content[:]}); err != nil {
								return err
							}
						}
						return nil
					})
				require.NoError(t, err)
				listed, err := r.exe.Lib().ListMediaFilePositions(ctx, media.ID, "", 10)
				require.NoError(t, err)
				for _, position := range listed {
					positions[position.Path] = position.ID
				}
				test.config.Media = &entity.ScanMedia{MediaId: media.ID, Identity: media.Identity, Profile: media.Profile}
			}
			for _, row := range []*Entry{
				observed("unreadable", positions["unreadable"], entity.ScanFinding_SCAN_FINDING_UNREADABLE),
				observed("missing", positions["missing"], entity.ScanFinding_SCAN_FINDING_MISSING),
				observed("stable", positions["stable"], entity.ScanFinding_SCAN_FINDING_NOT_CHECKED),
				observed("new", 0, entity.ScanFinding_SCAN_FINDING_UNREADABLE),
			} {
				require.NoError(t, r.db.Create(row).Error)
			}
			require.NoError(t, test.compare(r, context.Background(), test.config, &Scope{}))
			var rows []*Entry
			require.NoError(t, r.db.Find(&rows).Error)
			got := map[string]entity.ScanChange{}
			findings := map[string]entity.ScanFinding{}
			for _, row := range rows {
				got[row.Path], findings[row.Path] = row.MatchedChange, row.MatchedFinding
			}
			require.Equal(t, test.want, got)
			if test.config.Media != nil {
				require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNREADABLE, findings["unreadable"])
				require.Equal(t, entity.ScanFinding_SCAN_FINDING_MISSING, findings["missing"])
				require.Equal(t, entity.ScanFinding_SCAN_FINDING_UNVERIFIABLE, findings["stable"], "an entry without a read has no signature to compare")
			}
		})
	}
}
