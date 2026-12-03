package executor

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// The Volume Backend's own behavior is tested in internal/media; these tests need the Library or the
// Executor's flow.

const (
	diskDevice   = "/dev/disk/by-id/ata-TEST_HDD_0001"
	diskName     = "ata-TEST_HDD_0001"
	diskIdentity = "0b5ae8f7-9a1c-4a06-8e3a-6a3d2f1b9c11"
)

type volumeDiskFixture struct {
	exe     *Executor
	scripts *volumetest.Scripts
	logger  *logrus.Logger
	data    string
	work    string
}

// newVolumeDiskFixture makes one HDD named diskDevice, holding an ext4 filesystem with diskIdentity,
// and an executor with the stand-in scripts as the only Script group. mutate may change the facts.
func newVolumeDiskFixture(t *testing.T, mutate func(*volumetest.DiskFacts)) *volumeDiskFixture {
	t.Helper()
	s := volumetest.New(t)
	facts := volumetest.DiskFacts{Identity: diskIdentity, Format: "ext4", Label: "ARCHIVE", Type: "HDD", SerialNumber: "SN1", CapacityBytes: 8 << 40}
	if mutate != nil {
		mutate(&facts)
	}

	db := resourcetest.OpenCatalog(t)
	lib := library.New(db)
	require.NoError(t, lib.AutoMigrate())
	f := &volumeDiskFixture{scripts: s, work: t.TempDir(), logger: logrus.New()}
	f.logger.Out = new(bytes.Buffer)
	f.data = s.AddDisk(t, diskName, facts)
	groups := []devicepkg.ScriptGroup{{Name: "ext4", Types: []string{"HDD"}, Mount: s.Mount, Umount: s.Umount, Format: s.Format}}
	f.exe = New(nil, lib, nil, nil, Paths{Work: f.work}, Scripts{HardDisks: devicepkg.HardDiskScripts{Info: s.Info, Groups: groups}}, nil)
	f.exe.UseDiskProvider(volumetest.HostDisks{Disks: volumetest.Disks{{Device: diskDevice, CapacityBytes: 8 << 40, State: disk.Usable}}})
	require.NoError(t, f.exe.beginAttempt(1, func(error) {}))
	t.Cleanup(func() { f.exe.endAttempt(1) })
	return f
}

// identify holds and identifies the fixture's disk as the attempt's runner does.
func (f *volumeDiskFixture) identify(t *testing.T) *devicepkg.Identification {
	t.Helper()
	identified, err := f.exe.IdentifyDevice(context.Background(), 1, entity.MediaKind_MEDIA_KIND_VOLUME, diskDevice, nil, f.logger)
	require.NoError(t, err)
	return identified
}

func (f *volumeDiskFixture) mountPoint() string {
	return filepath.Join(f.work, "volumes", diskIdentity)
}

func TestOpenWriteSessionFormatsAHardDisk(t *testing.T) {
	ctx := context.Background()
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, func(facts *volumetest.DiskFacts) {
		*facts = volumetest.DiskFacts{Type: "HDD", CapacityBytes: 8 << 40}
	})
	target := func() *entity.ArchiveMediaTarget {
		return &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: diskDevice, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
			Name: " Photos ", Compression: offCompression(),
		}
	}
	checked, err := CheckWriteTarget(target())
	require.NoError(t, err)

	// FORMAT erases a blank disk and names the new record by the given name, trimmed by the check.
	session, err := f.exe.OpenWriteSession(ctx, 1, f.logger, nil, checked)
	require.NoError(t, err)
	formatted := f.scripts.Identity(t, diskName)
	require.NotEmpty(t, formatted)
	require.Equal(t, formatted, session.Media().Identity)
	require.Equal(t, "Photos", session.Media().Name)
	require.Positive(t, session.Media().CapacityBytes, "the capacity is the size of the filesystem at the first mount")
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)

	// A FORMAT that publishes nothing registers no Media; the disk keeps its new filesystem.
	stored, err := f.exe.Lib().GetMediaByIdentity(ctx, entity.MediaKind_MEDIA_KIND_VOLUME, formatted)
	require.NoError(t, err)
	require.Nil(t, stored)

	// An unregistered disk with a filesystem may be formatted again; a blank name takes the new identity.
	require.Equal(t, 1, f.scripts.FormatCalls(t))
	second := checked
	second.Name = ""
	session, err = f.exe.OpenWriteSession(ctx, 1, f.logger, nil, second)
	require.NoError(t, err)
	require.Equal(t, f.scripts.Identity(t, diskName), session.Media().Identity)
	require.Equal(t, session.Media().Identity, session.Media().Name)
	_, err = session.Finalize(ctx, nil)
	require.NoError(t, err)
}

func TestOpenWriteSessionRefusesToFormatARegisteredDisk(t *testing.T) {
	ctx := context.Background()
	volumetest.Host(t, nil, nil)
	f := newVolumeDiskFixture(t, nil)
	_, err := f.exe.Lib().CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskIdentity, Profile: entity.NewVolumeProfile("", false)})
	require.NoError(t, err)

	_, err = f.exe.OpenWriteSession(ctx, 1, f.logger, nil, &entity.ArchiveMediaTarget{
		Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: diskDevice, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT, Compression: offCompression(),
	})
	require.ErrorContains(t, err, "registered Volume")
	require.Zero(t, f.scripts.FormatCalls(t))
	require.NoDirExists(t, f.mountPoint())
}

func TestInspectVolumeDiskListsSignatures(t *testing.T) {
	volumetest.Host(t, []string{"sda1"}, map[string]string{
		"sda1": `{"signatures":[{"device":"sda1","offset":"0x438","type":"ext4","uuid":"1111-2222","label":"OLD"}]}`,
	})
	f := newVolumeDiskFixture(t, nil)
	_, _, signatures, err := f.exe.InspectMedia(context.Background(), entity.MediaKind_MEDIA_KIND_VOLUME, diskDevice)
	require.NoError(t, err)
	require.Equal(t, []disk.Signature{{Device: "sda1", Offset: "0x438", Type: "ext4", UUID: "1111-2222", Label: "OLD"}}, signatures)
}

func TestIdentifyDeviceRefusesAMediumWithoutAnIdentity(t *testing.T) {
	// A blank disk reports no filesystem; Restore and Media Scan cannot select a record without one.
	f := newVolumeDiskFixture(t, func(facts *volumetest.DiskFacts) { *facts = volumetest.DiskFacts{Type: "HDD"} })
	_, err := f.exe.IdentifyDevice(context.Background(), 1, entity.MediaKind_MEDIA_KIND_VOLUME, diskDevice, nil, f.logger)
	require.EqualError(t, err, `the loaded medium reports no identity, device="`+diskDevice+`"`)
}
