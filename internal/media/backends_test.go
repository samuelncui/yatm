package media

import (
	"context"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
)

func TestForWriteRoutesATapeByItsFormat(t *testing.T) {
	ltfs := &Descriptor{ID: 1, Identity: "ABC001", Profile: entity.NewTapeProfile(nil, "")}
	tar := &Descriptor{ID: 2, Identity: "ABC001", Profile: entity.NewTapeProfile(entity.NewTarFormat(entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, 4096), "")}
	profileOf := func(descriptor *Descriptor) *entity.MediaProfile {
		if descriptor == nil {
			return nil
		}
		return descriptor.Profile
	}
	format, appended := entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND
	for _, test := range []struct {
		name    string
		mode    entity.ArchiveWriteMode
		profile *entity.MediaProfile
		stored  *Descriptor
		want    Backend
		failure string
	}{
		{name: "format tar", mode: format, profile: profileOf(tar), want: &tarBackend{}},
		{name: "format LTFS", mode: format, profile: profileOf(ltfs), want: &ltfsBackend{}},
		{name: "format without a format", mode: format, failure: "Tape format is missing"},
		{name: "append to a tar record", mode: appended, stored: tar, want: &tarBackend{}},
		{name: "append to an LTFS record", mode: appended, stored: ltfs, want: &ltfsBackend{}},
		{name: "append takes the registered format whatever the request names", mode: appended, profile: profileOf(tar), stored: ltfs, want: &ltfsBackend{}},
		{name: "append to an unregistered barcode", mode: appended, failure: "APPEND requires available registered Tape Media"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := &Attempt{Media: func(_ context.Context, identity string) (*Descriptor, error) {
				require.Equal(t, "ABC001", identity)
				return test.stored, nil
			}}
			backend, err := (&Backends{}).ForWrite(t.Context(), a, &entity.ArchiveMediaTarget{
				Kind: entity.MediaKind_MEDIA_KIND_TAPE, Identity: "abc001", Mode: test.mode, Profile: test.profile,
			})
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				return
			}
			require.NoError(t, err)
			require.IsType(t, test.want, backend)
		})
	}

	// The other kinds take no record and no format.
	for kind, want := range map[entity.MediaKind]Backend{
		entity.MediaKind_MEDIA_KIND_VOLUME: &volumeBackend{}, entity.MediaKind_MEDIA_KIND_DISC: &discBackend{},
	} {
		backend, err := (&Backends{}).ForWrite(t.Context(), &Attempt{}, &entity.ArchiveMediaTarget{Kind: kind})
		require.NoError(t, err)
		require.IsType(t, want, backend)
	}
}
