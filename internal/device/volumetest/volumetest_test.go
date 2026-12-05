package volumetest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

func run(t *testing.T, script string, env ...string) error {
	t.Helper()
	cmd := exec.Command(script)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Log(string(out))
	}
	return err
}

func TestInfoReportsTheDiskFile(t *testing.T) {
	s := New(t)
	s.AddDisk(t, "ata-DEMO_0001", DiskFacts{Identity: "uuid-1", Format: "ext4", Type: "HDD", CapacityBytes: 10})
	out := filepath.Join(t.TempDir(), "out.json")
	require.NoError(t, run(t, s.Info, "DEVICE=/dev/disk/by-id/ata-DEMO_0001", "OUT="+out))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.JSONEq(t, `{"identity":"uuid-1","format":"ext4","label":"","type":"HDD","serial_number":"","sequential_write":false,"capacity_bytes":10}`, string(data))

	// An unknown device is a failed probe.
	require.Error(t, run(t, s.Info, "DEVICE=/dev/disk/by-id/missing", "OUT="+out))
}

func TestMountLinksAndUmountRestoresTheDirectory(t *testing.T) {
	s := New(t)
	data := s.AddDisk(t, "d1", DiskFacts{Identity: "u", Format: "ext4"})
	require.NoError(t, os.WriteFile(filepath.Join(data, "f"), []byte("x"), 0o644))
	point := filepath.Join(t.TempDir(), "point")
	require.NoError(t, os.Mkdir(point, 0o755))
	env := []string{"DEVICE=/dev/disk/by-id/d1", "MOUNT_POINT=" + point, "MEDIA_FORMAT=ext4"}

	require.NoError(t, run(t, s.Mount, env...))
	content, err := os.ReadFile(filepath.Join(point, "f"))
	require.NoError(t, err)
	require.Equal(t, "x", string(content))

	require.NoError(t, run(t, s.Umount, env...))
	info, err := os.Lstat(point)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	entries, err := os.ReadDir(point)
	require.NoError(t, err)
	require.Empty(t, entries)

	// A point that is not mounted is unmounted already.
	require.NoError(t, run(t, s.Umount, env...))
}

func TestMountRefusesAPointThatIsMountedAlready(t *testing.T) {
	s := New(t)
	first := s.AddDisk(t, "d1", DiskFacts{Identity: "u", Format: "ext4"})
	s.AddDisk(t, "d2", DiskFacts{Identity: "u", Format: "ext4"})
	require.NoError(t, os.WriteFile(filepath.Join(first, "f"), []byte("x"), 0o644))
	point := filepath.Join(t.TempDir(), "point")
	require.NoError(t, os.Mkdir(point, 0o755))

	require.NoError(t, run(t, s.Mount, "DEVICE=/dev/disk/by-id/d1", "MOUNT_POINT="+point, "MEDIA_FORMAT=ext4"))
	require.Error(t, run(t, s.Mount, "DEVICE=/dev/disk/by-id/d2", "MOUNT_POINT="+point, "MEDIA_FORMAT=ext4"))
	content, err := os.ReadFile(filepath.Join(point, "f"))
	require.NoError(t, err)
	require.Equal(t, "x", string(content), "the first mount is untouched")
}

func TestMountRefusesWhatTheBundledScriptRefuses(t *testing.T) {
	s := New(t)
	s.AddDisk(t, "blank", DiskFacts{})
	s.AddDisk(t, "ext4", DiskFacts{Identity: "u", Format: "ext4"})
	s.AddDisk(t, "lost", DiskFacts{Identity: "u", Format: "ext4"})
	require.NoError(t, os.RemoveAll(filepath.Join(s.Root, "lost")))

	for _, test := range []struct{ name, device, fs string }{
		{"a blank disk", "blank", "ext4"},
		{"an empty filesystem type", "ext4", ""},
		{"another filesystem type", "ext4", "xfs"},
		{"a missing data directory", "lost", "ext4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			point := filepath.Join(t.TempDir(), "point")
			require.NoError(t, os.Mkdir(point, 0o755))
			require.Error(t, run(t, s.Mount, "DEVICE=/dev/disk/by-id/"+test.device, "MOUNT_POINT="+point, "MEDIA_FORMAT="+test.fs))
			info, err := os.Lstat(point)
			require.NoError(t, err)
			require.True(t, info.IsDir(), "nothing is mounted")
		})
	}
}

func TestFormatEmptiesTheDiskAndGivesItAFreshIdentity(t *testing.T) {
	s := New(t)
	data := s.AddDisk(t, "d1", DiskFacts{Identity: "old", Format: "ext4", Label: "keep?", Type: "HDD", SerialNumber: "S1", CapacityBytes: 5})
	blank := s.AddDisk(t, "d2", DiskFacts{})
	require.NoError(t, os.WriteFile(filepath.Join(data, "f"), []byte("x"), 0o644))

	require.NoError(t, run(t, s.Format, "DEVICE=/dev/disk/by-id/d1", "MEDIA_NAME=New"))
	require.NoError(t, run(t, s.Format, "DEVICE=/dev/disk/by-id/d2", "MEDIA_NAME="))
	entries, err := os.ReadDir(data)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.Empty(t, mustReadDir(t, blank))
	require.Equal(t, 2, s.FormatCalls(t))

	pattern := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	require.Regexp(t, pattern, s.Identity(t, "d1"))
	require.Regexp(t, pattern, s.Identity(t, "d2"))
	require.NotEqual(t, s.Identity(t, "d1"), s.Identity(t, "d2"))
	raw, err := os.ReadFile(filepath.Join(s.Root, "d1.json"))
	require.NoError(t, err)
	require.Regexp(t, `"format":"ext4","label":"New","type":"HDD","serial_number":"S1","sequential_write":false,"capacity_bytes":5`, string(raw))

	// A label with a quote and a disk whose old label holds an escaped quote stay valid JSON.
	s.AddDisk(t, "d3", DiskFacts{Identity: "old", Format: "ext4", Label: `a"b`, Type: "SSD"})
	require.NoError(t, run(t, s.Format, "DEVICE=/dev/disk/by-id/d3", "MEDIA_NAME=say \"hi\""))
	var quoted DiskFacts
	raw3, err := os.ReadFile(filepath.Join(s.Root, "d3.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw3, &quoted))
	require.Equal(t, `say "hi"`, quoted.Label)
	require.Equal(t, "SSD", quoted.Type)

	// A failing format still counts as a call and changes nothing.
	before := s.Identity(t, "d1")
	s.FailFormat(t)
	require.Error(t, run(t, s.Format, "DEVICE=/dev/disk/by-id/d1", "MEDIA_NAME="))
	require.Equal(t, 4, s.FormatCalls(t))
	require.Equal(t, before, s.Identity(t, "d1"))
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	return entries
}
