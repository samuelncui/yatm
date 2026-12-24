package media

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

type testContentSource struct{}

func (testContentSource) Open(context.Context) (fs.File, error) {
	return nil, nil
}

type testContentTarget struct{}

func (testContentTarget) Open(context.Context, transfer.ContentMetadata) (transfer.ContentWriter, error) {
	return nil, nil
}

func (testContentTarget) Position() (*entity.StoragePosition, *int64) { return nil, nil }

func TestReferencesRequireExactlyOneVariant(t *testing.T) {
	// The native and endpoint variants are mutually exclusive at resolution.
	for _, test := range []struct {
		name   string
		source SourceRef
		target TargetRef
		valid  bool
	}{
		{name: "absent"},
		{name: "native", source: SourceRef{Path: "/source"}, target: TargetRef{Path: "/target"}, valid: true},
		{name: "endpoint", source: SourceRef{Content: testContentSource{}}, target: TargetRef{Content: testContentTarget{}}, valid: true},
		{name: "ambiguous", source: SourceRef{Path: "/source", Content: testContentSource{}}, target: TargetRef{Path: "/target", Content: testContentTarget{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.valid, test.source.Validate() == nil)
			require.Equal(t, test.valid, test.target.Validate() == nil)
		})
	}
}

func TestIsTargetNoSpace(t *testing.T) {
	// Every target-full identity is recognized through wrapping; other failures are not.
	for _, err := range []error{
		ErrTargetNoSpace, ErrCapacityBoundary, transfer.ErrTargetNoSpace, syscall.ENOSPC,
		fmt.Errorf("write, %w", syscall.ENOSPC), errors.Join(errors.New("other"), transfer.ErrTargetNoSpace),
	} {
		require.True(t, IsTargetNoSpace(err), err)
	}
	for _, err := range []error{nil, errors.New("other"), syscall.EIO} {
		require.False(t, IsTargetNoSpace(err), err)
	}
}

func TestCapabilitiesForProfile(t *testing.T) {
	// One source derives each kind's access and whether its content can change in place and carry
	// a signature cache: Tapes and Discs cannot, Volumes can.
	for _, tc := range []struct {
		name    string
		profile *entity.MediaProfile
		want    Capabilities
	}{
		{"Tape", entity.NewTapeProfile(nil, ""), Capabilities{Read: AccessSequential, Write: AccessSequential}},
		{"Disc", entity.NewDiscProfile(""), Capabilities{Read: AccessRandom, Write: AccessSequential}},
		{"HDD Volume", entity.NewVolumeProfile("", false),
			Capabilities{Read: AccessConcurrentRandom, Write: AccessConcurrentRandom, Mutable: true, SignatureCache: true}},
		{"HM-SMR Volume", entity.NewVolumeProfile("", true),
			Capabilities{Read: AccessConcurrentRandom, Write: AccessSequential, Mutable: true, SignatureCache: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capabilities, err := CapabilitiesForProfile(tc.profile)
			require.NoError(t, err)
			require.Equal(t, tc.want, capabilities)
			converted := capabilities.ToEntity()
			require.Equal(t, accessToEntity(tc.want.Read), converted.Read)
			require.Equal(t, accessToEntity(tc.want.Write), converted.Write)
			require.Equal(t, tc.want.Mutable, converted.Mutable)
			require.Equal(t, tc.want.SignatureCache, converted.SignatureCache)
		})
	}
}

func TestReadFailureClassification(t *testing.T) {
	for _, err := range []error{syscall.ENODEV, syscall.ENXIO, tape.ErrUncertain, tape.ErrOwnershipUnknown, tape.ErrBusy,
		ErrReadUnavailable} {
		if !IsReadUnavailable(fmt.Errorf("wrapped, %w", err)) {
			t.Errorf("IsReadUnavailable(%v) = false", err)
		}
	}
	for _, err := range []error{syscall.EIO, os.ErrNotExist, os.ErrPermission} {
		if IsReadUnavailable(err) {
			t.Errorf("IsReadUnavailable(%v) = true", err)
		}
	}
	if !IsReadIOError(syscall.EIO) || IsReadIOError(os.ErrNotExist) || IsReadIOError(&tape.CommandError{Sense: tape.Sense{Key: 4}}) {
		t.Error("IsReadIOError classifies EIO, missing files or hardware errors wrongly")
	}
}
