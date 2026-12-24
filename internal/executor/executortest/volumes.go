// Package executortest gives tests of an Executor made-up Hard disks of the volumetest stand-ins,
// whether a directory's filesystem gives native identity, with a skip for tests that rely on it, and a
// wait for an attempt that waits for its Media lease.
package executortest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/samuelncui/yatm/internal/device"
	"github.com/samuelncui/yatm/internal/device/disk"
	"github.com/samuelncui/yatm/internal/device/volumetest"
	"github.com/samuelncui/yatm/internal/executor"
)

// Volumes is the disk provider and the Script group of the made-up disks added to it.
type Volumes struct {
	Scripts *volumetest.Scripts
	disks   volumetest.Disks
	byID    map[string][2]string
}

var _ disk.Provider = (*Volumes)(nil)

// New lays the stand-in scripts out in a temporary directory.
func New(t testing.TB) *Volumes { return &Volumes{Scripts: volumetest.New(t)} }

func (v *Volumes) List(ctx context.Context) ([]disk.Disk, error) { return v.disks.List(ctx) }

func (v *Volumes) Check(ctx context.Context, device string) (disk.Disk, error) {
	return v.disks.Check(ctx, device)
}

func (v *Volumes) Signatures(ctx context.Context, device string) ([]disk.Signature, error) {
	return v.disks.Signatures(ctx, device)
}

// Configure sets the volume scripts and the only Script group, which lists both Volume types.
func (v *Volumes) Configure(scripts *executor.Scripts) {
	scripts.HardDisks = device.HardDiskScripts{Info: v.Scripts.Info, Groups: []device.ScriptGroup{{
		Name: "ext4", Types: []string{"HDD", "HM-SMR"}, Mount: v.Scripts.Mount, Umount: v.Scripts.Umount, Format: v.Scripts.Format,
	}}}
}

// Use makes the executor list and check these disks.
func (v *Volumes) Use(exe *executor.Executor) { exe.UseDiskProvider(v) }

// Add attaches a usable disk holding an ext4 filesystem with a new identity. It returns the device, the
// identity and the directory the filesystem's files are in.
func (v *Volumes) Add(t testing.TB, name string, sequentialWrite bool) (device, identity, dir string) {
	t.Helper()
	identity = uuid.NewString()
	volumeType := "HDD"
	if sequentialWrite {
		volumeType = "HM-SMR"
	}
	dir = v.Scripts.AddDisk(t, name, volumetest.DiskFacts{
		Identity: identity, Format: "ext4", Label: name, Type: volumeType, SerialNumber: "SN-" + name,
		SequentialWrite: sequentialWrite, CapacityBytes: 8 << 40,
	})

	// The session reports the resolved root, so a symlinked temporary directory (macOS) must be resolved too.
	var err error
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	device = "/dev/disk/by-id/" + name
	if v.byID == nil {
		v.byID = map[string][2]string{}
	}
	v.byID[identity] = [2]string{device, dir}
	v.disks = append(v.disks, disk.Disk{Device: device, CapacityBytes: 8 << 40, State: disk.Usable})
	return device, identity, dir
}

// Suggest makes the info stand-in of the disk name report name as the Volume name it suggests.
func (v *Volumes) Suggest(t testing.TB, name, suggested string) {
	t.Helper()
	path := filepath.Join(v.Scripts.Root, name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var facts volumetest.DiskFacts
	if err := json.Unmarshal(data, &facts); err != nil {
		t.Fatal(err)
	}
	facts.Name = suggested
	v.Scripts.AddDisk(t, name, facts)
}

// AddBlank attaches a usable disk with no filesystem, which a FORMAT may erase. It returns the device.
func (v *Volumes) AddBlank(t testing.TB, name string) (device string) {
	t.Helper()
	v.Scripts.AddDisk(t, name, volumetest.DiskFacts{Type: "HDD", SerialNumber: "SN-" + name, CapacityBytes: 8 << 40})
	device = "/dev/disk/by-id/" + name
	v.disks = append(v.disks, disk.Disk{Device: device, CapacityBytes: 8 << 40, State: disk.Usable})
	return device
}

// Device returns the device of the disk whose filesystem has the identity.
func (v *Volumes) Device(identity string) string { return v.byID[identity][0] }

// Dir returns the directory of the files of the disk whose filesystem has the identity.
func (v *Volumes) Dir(identity string) string { return v.byID[identity][1] }

// Identity returns the filesystem identity of the disk at the device.
func (v *Volumes) Identity(device string) string {
	for identity, value := range v.byID {
		if value[0] == device {
			return identity
		}
	}
	return ""
}
