package volumetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/samuelncui/yatm/internal/device/disk"
)

func TestDisks(t *testing.T) {
	disks := Disks{
		{Device: "/dev/disk/by-id/ata-DEMO_HDD_0001", CapacityBytes: 8 << 40, State: disk.Usable},
		{Device: "/dev/disk/by-id/ata-DEMO_HDD_0002", CapacityBytes: 4 << 40, State: disk.MountedElsewhere, Detail: "mounted at /mnt/demo"},
	}
	ctx := context.Background()

	listed, err := disks.List(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed %+v, %v", listed, err)
	}
	got, err := disks.Check(ctx, "/dev/disk/by-id/ata-DEMO_HDD_0002")
	if err != nil || got.State != disk.MountedElsewhere {
		t.Fatalf("checked %+v, %v", got, err)
	}
	if _, err := disks.Check(ctx, "/dev/disk/by-id/ata-OTHER"); !errors.Is(err, disk.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestDisksCheckFollowsLinks(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "sda")
	if err := os.WriteFile(node, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(dir, "ata-X"), filepath.Join(dir, "wwn-X")
	for _, link := range []string{first, second} {
		if err := os.Symlink(node, link); err != nil {
			t.Fatal(err)
		}
	}

	// A disk listed by one link is found by another link of the same node.
	disks := Disks{{Device: first, State: disk.Usable}}
	got, err := disks.Check(context.Background(), second)
	if err != nil || got.Device != first {
		t.Fatalf("checked %+v, %v", got, err)
	}
}
