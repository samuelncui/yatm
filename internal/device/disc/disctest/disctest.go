// Package disctest stands in for the Disc info script in tests of code that reads a configured Disc device.
package disctest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// discInfo reports the stand-in disc DEVICE the way the bundled Disc info script reports a disc: the
// image's TYPE, UUID, LABEL and optional NAME lines become format, identity, label and the suggested
// `name`. An empty or missing image is a blank disc.
const discInfo = `#!/bin/sh
set -eu
type= uuid= label= name=
if [ -s "$DEVICE" ]; then
	while IFS='=' read -r key value; do
		case "$key" in
		TYPE) type=$value ;;
		UUID) uuid=$value ;;
		LABEL) label=$value ;;
		NAME) name=$value ;;
		esac
	done < "$DEVICE"
	printf '{"identity":"%s","format":"%s","label":"%s","name":"%s","blank":false,"capacity_bytes":0}\n' "$uuid" "$type" "$label" "$name" > "$OUT"
else
	printf '{"identity":"","blank":true,"capacity_bytes":0}\n' > "$OUT"
fi
`

// DiscInfo writes a Disc info script stand-in for the discs WriteDisc writes and returns its path.
func DiscInfo(t testing.TB) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "disc_info")
	if err := os.WriteFile(filename, []byte(discInfo), 0o755); err != nil {
		t.Fatal(err)
	}
	return filename
}

// WriteDisc writes a stand-in disc with the given UUID and label, which DiscInfo reports as an
// ISO 9660 filesystem, and returns its path.
func WriteDisc(t testing.TB, uuid, label string) string {
	t.Helper()
	return WriteDiscSuggesting(t, uuid, label, "")
}

// WriteDiscSuggesting is WriteDisc with a suggested name, which DiscInfo reports as `name`.
func WriteDiscSuggesting(t testing.TB, uuid, label, name string) string {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "disc.img")
	if err := os.WriteFile(filename, fmt.Appendf(nil, "TYPE=iso9660\nUUID=%s\nLABEL=%s\nNAME=%s\n", uuid, label, name), 0o600); err != nil {
		t.Fatal(err)
	}
	return filename
}
