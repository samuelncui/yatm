package volumetest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/device/disk"
)

// HostDisks is Disks that report the signatures the lsblk and wipefs stand-ins of Host print.
type HostDisks struct{ Disks }

func (d HostDisks) Signatures(ctx context.Context, device string) ([]disk.Signature, error) {
	return disk.ListSignatures(ctx, device)
}

// Host puts stand-in lsblk and wipefs on PATH, as the machine's provider would run them to list what a
// disk holds. signatures maps a device base name to the wipefs JSON it prints; partitions are the lsblk
// children of the disk. It returns the directory the stand-ins record their calls in.
func Host(t testing.TB, partitions []string, signatures map[string]string) string {
	t.Helper()
	bin := t.TempDir()
	var children []string
	for _, partition := range partitions {
		children = append(children, fmt.Sprintf(`{"name":"/dev/%s","type":"part"}`, partition))
	}
	tree := fmt.Sprintf(`{"blockdevices":[{"name":"/dev/sda","type":"disk","children":[%s]}]}`, strings.Join(children, ","))
	write(t, filepath.Join(bin, "lsblk.out"), tree, 0o644)
	script(t, filepath.Join(bin, "lsblk"), fmt.Sprintf("cat %s", strconv.Quote(filepath.Join(bin, "lsblk.out"))))
	for name, output := range signatures {
		write(t, filepath.Join(bin, "wipefs."+name), output, 0o644)
	}
	script(t, filepath.Join(bin, "wipefs"), fmt.Sprintf(
		`echo "$*" >> %s
f=%s/wipefs.$(basename "$3")
if [ -f "$f" ]; then cat "$f"; fi`, strconv.Quote(filepath.Join(bin, "wipefs.calls")), strconv.Quote(bin)))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return bin
}

// WipefsCalls are the arguments of each wipefs run Host's stand-in recorded.
func WipefsCalls(t testing.TB, bin string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bin, "wipefs.calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func script(t testing.TB, filename, body string) {
	t.Helper()
	write(t, filename, "#!/bin/sh\nset -eu\n"+body+"\n", 0o755)
}

func write(t testing.TB, filename, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filename, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
