package apis_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/apis"
	devicepkg "github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/resource/resourcetest"
	"github.com/stretchr/testify/require"
)

func TestDeviceDiscoveryListsBusyConfigurationWithoutCartridgeProbe(t *testing.T) {
	// The cartridge adapter must stay unused by list polling and passive device discovery.
	root := t.TempDir()
	trap := filepath.Join(root, "probe-was-run")
	readInfo := filepath.Join(root, "readinfo")
	require.NoError(t, os.WriteFile(readInfo, []byte("#!/bin/sh\necho run >> '"+trap+"'\nprintf '{\"barcode\":\"ABC001\"}' > \"$OUT\"\n"), 0755))
	held, hold := holdableScript(t, readInfo)
	devices := []string{filepath.Join(root, "z-device"), filepath.Join(root, "a-device")}
	exe := executor.New(nil, nil, nil, devices, executor.Paths{Work: filepath.Join(root, "work")}, executor.Scripts{Tapes: devicepkg.TapeScripts{ReadInfo: held}}, nil)
	lib := library.New(resourcetest.OpenCatalog(t))
	require.NoError(t, lib.AutoMigrate())
	client := entity.NewMediaServiceClient(domainConnection(t, apis.New(lib, exe, nil)))

	// One identification holds the first drive and is the only run of the adapter in this test.
	release := hold.hold(t, func() error {
		_, err := client.Inspect(context.Background(), &entity.InspectMediaRequest{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Device: devices[0]})
		return err
	})

	// The wire response retains every configured name and presents occupied devices instead of omitting them.
	listed, err := client.ListDevices(context.Background(), &entity.ListDevicesRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Devices, 2)
	require.Equal(t, devices[1], listed.Devices[0].Device)
	require.False(t, listed.Devices[0].Busy)
	require.Equal(t, devices[0], listed.Devices[1].Device)
	require.True(t, listed.Devices[1].Busy)
	require.NotEmpty(t, listed.Devices[1].Detail)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_TAPE, listed.Devices[1].Kind)

	// Passive busy and missing-raw-facts reports never execute the cartridge loading adapter again.
	busy, err := client.InspectDevice(context.Background(), &entity.InspectDeviceRequest{Device: devices[0]})
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_BUSY, busy.Reason)
	require.Nil(t, busy.ObservedAtNs)
	missing, err := client.InspectDevice(context.Background(), &entity.InspectDeviceRequest{Device: devices[1]})
	require.NoError(t, err)
	require.Equal(t, entity.DeviceReason_DEVICE_REASON_TRANSPORT_UNAVAILABLE, missing.Reason)
	_, err = client.InspectDevice(context.Background(), &entity.InspectDeviceRequest{Device: filepath.Join(root, "unconfigured")})
	require.ErrorContains(t, err, "not configured")
	_, err = client.InspectDevice(context.Background(), &entity.InspectDeviceRequest{Device: devices[1], WriteTarget: &entity.ArchiveMediaTarget{Kind: entity.MediaKind_MEDIA_KIND_TAPE, Compression: offCompression(), Device: devices[0]}})
	require.ErrorContains(t, err, "write target device differs")
	require.NoError(t, release())
	runs, err := os.ReadFile(trap)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(runs), "only the held identification ran the adapter")
}

func TestDeviceDiscoveryListsDiscDevicesWithoutHardware(t *testing.T) {
	exe := executor.NewWithCatalog(nil, nil, nil, nil, []string{"/dev/nst0"}, []string{os.DevNull}, executor.Paths{}, executor.Scripts{}, nil)
	client := entity.NewMediaServiceClient(domainConnection(t, apis.New(nil, exe, nil)))

	// Disc entries follow the Tape entries and report their kind.
	listed, err := client.ListDevices(context.Background(), &entity.ListDevicesRequest{})
	require.NoError(t, err)
	require.Len(t, listed.Devices, 2)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_TAPE, listed.Devices[0].Kind)
	require.Equal(t, os.DevNull, listed.Devices[1].Device)
	require.Equal(t, entity.DeviceKind_DEVICE_KIND_DISC, listed.Devices[1].Kind)

	// Device inspection is for Tape devices only.
	_, err = client.InspectDevice(context.Background(), &entity.InspectDeviceRequest{Device: os.DevNull})
	require.ErrorContains(t, err, "Tape device is not configured")
}
