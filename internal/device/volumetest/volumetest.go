// Package volumetest stands in for the machine's hard disks and their Volume scripts in tests and the
// Demo. A made-up device maps to a prepared directory: the info stand-in reports <root>/<device>.json,
// the mount stand-in links the mount point to <root>/<device>/data, and the format stand-in empties that
// directory and gives the disk a fresh filesystem UUID. Tests call New; the Demo uses the same scripts
// through Install, which needs no testing.TB.
package volumetest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// DiskFacts is what the info stand-in reports for a device: the Volume info script's keys.
type DiskFacts struct {
	Identity     string `json:"identity"`
	Format       string `json:"format"`
	Label        string `json:"label"`
	Type         string `json:"type"`
	SerialNumber string `json:"serial_number"`
	// Name is the suggested Volume name; omitted when empty, as a script that does not report it.
	Name            string `json:"name,omitempty"`
	SequentialWrite bool   `json:"sequential_write"`
	CapacityBytes   int64  `json:"capacity_bytes"`
}

// Scripts holds the stand-in script paths, laid out under Root.
type Scripts struct {
	Root   string
	Info   string
	Mount  string
	Umount string
	Format string
}

const info = `#!/bin/sh
set -eu
echo "$(basename "$DEVICE")" >> "%ROOT%/info-calls"
cp "%ROOT%/$(basename "$DEVICE").json" "$OUT"
`

// mount refuses what the bundled script refuses: a disk without a filesystem, a MEDIA_FORMAT that is not
// the disk's format, a disk whose data directory is missing and a mount point that is mounted already.
const mount = `#!/bin/sh
set -eu
root='%ROOT%'
name=$(basename "$DEVICE")
format=$(sed -n 's/.*"format":"\([^"]*\)".*/\1/p' "$root/$name.json")
if [ -z "${MEDIA_FORMAT:-}" ] || [ "$MEDIA_FORMAT" != "$format" ]; then
	echo "no $MEDIA_FORMAT filesystem on $name" >&2
	exit 1
fi
if [ ! -d "$root/$name/data" ]; then
	echo "no data directory for $name" >&2
	exit 1
fi
if [ -L "$MOUNT_POINT" ]; then
	echo "$MOUNT_POINT is already mounted" >&2
	exit 1
fi
rmdir "$MOUNT_POINT"
ln -s "$root/$name/data" "$MOUNT_POINT"
`

const umount = `#!/bin/sh
set -eu
if [ -L "$MOUNT_POINT" ]; then rm -f "$MOUNT_POINT"; fi
mkdir -p "$MOUNT_POINT"
`

// format keeps the disk's other facts and replaces identity, format and label.
const format = `#!/bin/sh
set -eu
root='%ROOT%'
name=$(basename "$DEVICE")
echo "$name" >> "$root/format-calls"
if [ -e "$root/fail-format" ]; then
	echo "format failed" >&2
	exit 1
fi
mkdir -p "$root/$name/data"
find "$root/$name/data" -mindepth 1 -delete
hex=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
uuid=$(printf '%s' "$hex" | sed 's/^\(........\)\(....\)\(....\)\(....\)\(............\)$/\1-\2-\3-\4-\5/')
label=$(printf '%s' "${MEDIA_NAME:-}" | tr -d '\000-\037' | sed 's/\\/\\\\/g; s/"/\\"/g')
rest=$(sed -E -e 's/"identity":"(\\.|[^"\\])*",*//' -e 's/"format":"(\\.|[^"\\])*",*//' -e 's/"label":"(\\.|[^"\\])*",*//' -e 's/^\{//' -e 's/,*\}$//' "$root/$name.json")
if [ -n "$rest" ]; then rest=",$rest"; fi
printf '{"identity":"%s","format":"ext4","label":"%s"%s}\n' "$uuid" "$label" "$rest" > "$root/$name.json.new"
mv "$root/$name.json.new" "$root/$name.json"
`

// Install lays the four stand-in scripts out in dir, which must exist.
func Install(dir string) (*Scripts, error) {
	s := &Scripts{Root: dir, Info: filepath.Join(dir, "volume_info"), Mount: filepath.Join(dir, "mount"), Umount: filepath.Join(dir, "umount"), Format: filepath.Join(dir, "format")}
	for filename, body := range map[string]string{s.Info: info, s.Mount: mount, s.Umount: umount, s.Format: format} {
		body = strings.ReplaceAll(body, "%ROOT%", dir)
		if err := os.WriteFile(filename, []byte(body), 0o755); err != nil {
			return nil, fmt.Errorf("write stand-in script failed, %w", err)
		}
	}
	return s, nil
}

// New lays the stand-in scripts out in a temporary directory.
func New(t testing.TB) *Scripts {
	t.Helper()
	s, err := Install(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Add makes the device name known with its facts and an empty data directory, and returns that
// directory. Facts with no identity are a blank disk.
func (s *Scripts) Add(name string, facts DiskFacts) (string, error) {
	data, err := json.Marshal(facts)
	if err != nil {
		return "", fmt.Errorf("encode the facts of %s failed, %w", name, err)
	}
	if err := os.WriteFile(filepath.Join(s.Root, name+".json"), append(data, '\n'), 0o644); err != nil {
		return "", fmt.Errorf("write the facts of %s failed, %w", name, err)
	}

	dir := filepath.Join(s.Root, name, "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create the data directory of %s failed, %w", name, err)
	}
	return dir, nil
}

// AddDisk is Add for tests.
func (s *Scripts) AddDisk(t testing.TB, name string, facts DiskFacts) string {
	t.Helper()
	dir, err := s.Add(name, facts)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// Identity reads the identity the info stand-in reports for the device now.
func (s *Scripts) Identity(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Root, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var facts DiskFacts
	if err := json.Unmarshal(data, &facts); err != nil {
		t.Fatal(err)
	}
	return facts.Identity
}

// FailFormat makes every later format call exit 1.
func (s *Scripts) FailFormat(t testing.TB) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Root, "fail-format"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// FormatCalls counts the format stand-in's calls, failed ones included.
func (s *Scripts) FormatCalls(t testing.TB) int { return s.calls(t, "format-calls") }

// InfoCalls counts the info stand-in's calls, so a test can tell how often a disk was identified.
func (s *Scripts) InfoCalls(t testing.TB) int { return s.calls(t, "info-calls") }

func (s *Scripts) calls(t testing.TB, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.Root, name))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}
