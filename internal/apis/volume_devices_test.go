package apis_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

const (
	usableDisk  = "/dev/disk/by-id/ata-TEST_HDD_0001"
	blankDisk   = "/dev/disk/by-id/ata-TEST_HDD_0002"
	mountedDisk = "/dev/disk/by-id/ata-TEST_HDD_0003"
	claimedDisk = "/dev/disk/by-id/ata-TEST_HDD_0004"
	diskUUID    = "0b5ae8f7-9a1c-4a06-8e3a-6a3d2f1b9c11"
)

type volumeDevicesFixture struct {
	lib    *library.Library
	client entity.MediaServiceClient
	exe    *executor.Executor
	root   string
	// hold stops the next run of the Info script, so that an identification keeps its disk's lease.
	hold *scriptHold
}

// newVolumeDevicesFixture serves four made-up disks; groups are the configured Script groups.
func newVolumeDevicesFixture(t *testing.T, groups []device.ScriptGroup) *volumeDevicesFixture {
	t.Helper()
	scripts := volumetest.New(t)
	scripts.AddDisk(t, filepath.Base(usableDisk), volumetest.DiskFacts{Identity: diskUUID, Format: "ext4", Label: "ARCHIVE", Type: "HDD", SerialNumber: "SN1"})
	scripts.AddDisk(t, filepath.Base(blankDisk), volumetest.DiskFacts{Type: "HDD", SerialNumber: "SN2", Name: "Model SN2"})
	scripts.AddDisk(t, filepath.Base(mountedDisk), volumetest.DiskFacts{Identity: "other", Format: "ext4", Type: "HDD"})
	scripts.AddDisk(t, filepath.Base(claimedDisk), volumetest.DiskFacts{Type: "HDD"})

	info, hold := holdableScript(t, scripts.Info)
	db := resourcetest.OpenCatalog(t)
	lib := library.New(resourcetest.OpenCatalog(t))
	require.NoError(t, lib.AutoMigrate())
	exe := executor.New(db, lib, nil, nil, executor.Paths{Work: t.TempDir()}, executor.Scripts{HardDisks: device.HardDiskScripts{Info: info, Groups: groups}}, nil)
	require.NoError(t, exe.AutoMigrate())
	exe.UseDiskProvider(volumetest.Disks{
		{Device: usableDisk, CapacityBytes: 8 << 40, State: disk.Usable},
		{Device: blankDisk, CapacityBytes: 4 << 40, State: disk.Usable},
		{Device: mountedDisk, CapacityBytes: 2 << 40, State: disk.MountedElsewhere, Detail: "mounted at /mnt/x"},
		{Device: claimedDisk, CapacityBytes: 1 << 40, State: disk.Claimed, Detail: "held by md0"},
	})
	return &volumeDevicesFixture{lib: lib, exe: exe, root: scripts.Root, hold: hold, client: entity.NewMediaServiceClient(domainConnection(t, apis.New(lib, exe, nil)))}
}

// holdDisk keeps the disk leased by an identification that waits in the Info script until released.
func (f *volumeDevicesFixture) holdDisk(t *testing.T, device string) (release func() error) {
	t.Helper()
	return f.hold.hold(t, func() error {
		_, err := f.inspect(device)
		return err
	})
}

func (f *volumeDevicesFixture) inspect(device string) (*entity.InspectMediaResponse, error) {
	return f.client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Device: device})
}

var testGroups = []device.ScriptGroup{
	{Name: "ext4", Types: []string{"HDD"}, Format: "/bin/true"},
	{Name: "zonefs", Types: []string{"HM-SMR"}},
}

func TestListDevicesOffersHardDisksOnlyWithScriptGroups(t *testing.T) {
	ctx := context.Background()

	// Without a Script group no Hard disk is listed.
	none := newVolumeDevicesFixture(t, nil)
	listed, err := none.client.ListDevices(ctx, &entity.ListDevicesRequest{})
	require.NoError(t, err)
	require.Empty(t, listed.Devices)
	require.Empty(t, listed.ScriptGroups)

	// With groups, every disk is listed with its state, capacity and detail, and the groups in order.
	f := newVolumeDevicesFixture(t, testGroups)
	release := f.holdDisk(t, usableDisk)
	listed, err = f.client.ListDevices(ctx, &entity.ListDevicesRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Devices, 4)
	for _, device := range listed.Devices {
		require.Equal(t, entity.DeviceKind_DEVICE_KIND_VOLUME, device.Kind)
	}
	require.Equal(t, usableDisk, listed.Devices[0].Device)
	require.Equal(t, entity.DeviceState_DEVICE_STATE_USABLE, listed.Devices[0].State)
	require.EqualValues(t, int64(8<<40), listed.Devices[0].CapacityBytes)
	require.True(t, listed.Devices[0].Busy)
	require.False(t, listed.Devices[1].Busy)
	require.Equal(t, entity.DeviceState_DEVICE_STATE_MOUNTED_ELSEWHERE, listed.Devices[2].State)
	require.Equal(t, "mounted at /mnt/x", listed.Devices[2].Detail)
	require.Equal(t, entity.DeviceState_DEVICE_STATE_CLAIMED, listed.Devices[3].State)
	require.Equal(t, "held by md0", listed.Devices[3].Detail)
	require.Len(t, listed.ScriptGroups, 2)
	require.Equal(t, "ext4", listed.ScriptGroups[0].Name)
	require.Equal(t, []string{"HDD"}, listed.ScriptGroups[0].Types)
	require.True(t, listed.ScriptGroups[0].CanFormat)
	require.Equal(t, "zonefs", listed.ScriptGroups[1].Name)
	require.False(t, listed.ScriptGroups[1].CanFormat)

	// Listing identifies nothing: the held identification is the only run of the Info script.
	require.NoError(t, release())
	data, err := os.ReadFile(filepath.Join(f.root, "info-calls"))
	require.NoError(t, err)
	require.Len(t, strings.Fields(string(data)), 1)
}

func TestInspectVolumeIdentifiesTheDiskOnceAndRecommendsAGroup(t *testing.T) {
	ctx := context.Background()
	f := newVolumeDevicesFixture(t, testGroups)

	// A disk without a record reports its profile and the group recommended for its type.
	reply, err := f.inspect(" " + usableDisk + " ")
	require.NoError(t, err)
	require.Equal(t, diskUUID, reply.Identity)
	require.Nil(t, reply.Media)
	require.Equal(t, "HDD", reply.Profile.GetType())
	require.Equal(t, "SN1", reply.Profile.GetSerialNumber())
	require.Equal(t, "ARCHIVE", reply.Profile.GetLabel())
	require.Equal(t, diskUUID, reply.DefaultName, "without a suggested name the identity names the record")
	require.Equal(t, "ext4", reply.RecommendedScriptGroup)
	data, err := os.ReadFile(filepath.Join(f.root, "info-calls"))
	require.NoError(t, err)
	require.Len(t, strings.Fields(string(data)), 1)

	// Once a Volume record has that identity, the reply carries it.
	stored, err := f.lib.CreateMedia(ctx, &library.Media{Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Identity: diskUUID, Name: "archive", Profile: entity.NewVolumeProfile("SN1", false)})
	require.NoError(t, err)
	reply, err = f.inspect(usableDisk)
	require.NoError(t, err)
	require.Equal(t, stored.ID, reply.GetMedia().GetId())
	require.Equal(t, entity.MediaKind_MEDIA_KIND_VOLUME, reply.Media.Kind)
	require.Equal(t, int64(0), reply.FileCount)
	require.Nil(t, reply.LastWrittenAtNs)

	// A blank disk has no identity and no record.
	reply, err = f.inspect(blankDisk)
	require.NoError(t, err)
	require.Empty(t, reply.Identity)
	require.Nil(t, reply.Media)
	require.Equal(t, "SN2", reply.Profile.GetSerialNumber())
	require.Equal(t, "Model SN2", reply.DefaultName)
}

func TestInspectVolumeRecommendsNothingForAnUnlistedType(t *testing.T) {
	f := newVolumeDevicesFixture(t, []device.ScriptGroup{{Name: "zonefs", Types: []string{"HM-SMR"}}})
	reply, err := f.inspect(usableDisk)
	require.NoError(t, err)
	require.Empty(t, reply.RecommendedScriptGroup)
}

func TestInspectVolumeRefusesUnusableDisks(t *testing.T) {
	f := newVolumeDevicesFixture(t, testGroups)

	_, err := f.inspect(mountedDisk)
	require.ErrorContains(t, err, "not usable")
	require.ErrorContains(t, err, "mounted at /mnt/x")
	_, err = f.inspect(claimedDisk)
	require.ErrorContains(t, err, "held by md0")
	_, err = f.inspect("/dev/disk/by-id/ata-MISSING")
	require.ErrorContains(t, err, "check Volume disk failed")

	// Refused disks are never identified, and each refusal releases the disk's own lease.
	require.NoFileExists(t, filepath.Join(f.root, "info-calls"))
	listed, err := f.client.ListDevices(context.Background(), &entity.ListDevicesRequest{})
	require.NoError(t, err)
	for _, device := range listed.Devices {
		require.False(t, device.Busy, device.Device)
	}

	// Without a Script group no disk is usable.
	none := newVolumeDevicesFixture(t, nil)
	_, err = none.inspect(usableDisk)
	require.ErrorContains(t, err, "no Script group is configured")
}

func TestInspectVolumeIsRefusedWhileBusy(t *testing.T) {
	f := newVolumeDevicesFixture(t, testGroups)
	release := f.holdDisk(t, usableDisk)
	_, err := f.inspect(usableDisk)
	require.ErrorContains(t, err, "inspect Volume disk is busy")
	require.NoError(t, release())
	_, err = f.inspect(usableDisk)
	require.NoError(t, err)
}

func TestInspectRejectsAnUnsupportedKind(t *testing.T) {
	f := newVolumeDevicesFixture(t, testGroups)
	_, err := f.client.Inspect(context.Background(), &entity.InspectMediaRequest{Device: usableDisk})
	require.ErrorContains(t, err, "kind is not supported")
}

type failingDisks struct{ volumetest.Disks }

func (failingDisks) List(context.Context) ([]disk.Disk, error) {
	return nil, errors.New("lsblk offline")
}

func TestListDevicesSurvivesAHardDiskListingFailure(t *testing.T) {
	f := newVolumeDevicesFixture(t, testGroups)
	f.exe.UseDiskProvider(failingDisks{})
	listed, err := f.client.ListDevices(context.Background(), &entity.ListDevicesRequest{})
	require.NoError(t, err)
	require.Empty(t, listed.Devices)
	require.Len(t, listed.ScriptGroups, 2)
}
