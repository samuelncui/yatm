package device

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

func identifyTapeWith(t *testing.T, output string) (*Identification, error) {
	t.Helper()
	script := writeTestScript(t, "read-info", fmt.Sprintf("printf '%%s\\n' %s > \"$OUT\"", strconv.Quote(output)))
	tapes := NewTapes(NewQueue(), nil, TapeScripts{ReadInfo: script}, t.TempDir())
	return tapes.Identify(context.Background(), nil, "/dev/nst0", nil)
}

func TestIdentifyTapeValidatesScriptResult(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    Identification
		wantErr string
	}{
		{name: "historical barcode", raw: `{"barcode":"ABC001L5"}`, want: Identification{Identity: "ABC001"}},
		{name: "six characters", raw: `{"barcode":"abc001"}`, want: Identification{Identity: "ABC001"}},
		{name: "empty barcode", raw: `{"barcode":""}`},
		{name: "historical lower case suffix", raw: `{"barcode":"abc001l5"}`, want: Identification{Identity: "ABC001"}},
		{name: "identity", raw: `{"identity":"ABC001"}`, want: Identification{Identity: "ABC001"}},
		{name: "empty identity", raw: `{"identity":""}`},
		{name: "identity with a media suffix", raw: `{"identity":"abc001l5"}`, want: Identification{Identity: "ABC001"}},
		{name: "identity wins over barcode", raw: `{"identity":"ABC001","barcode":"XYZ999L5"}`, want: Identification{Identity: "ABC001"}},
		{name: "empty identity wins over barcode", raw: `{"identity":"","barcode":"XYZ999L5"}`},
		{
			name: "every fact",
			raw:  `{"identity":"ABC001L5","type":"LTO-5","serial_number":"S1","label":"L","format":"ltfs","sequential_write":true,"capacity_bytes":1500}`,
			want: Identification{
				Identity: "ABC001", Type: "LTO-5", SerialNumber: "S1", Label: "L", Format: "ltfs", SequentialWrite: true, CapacityBytes: 1500,
			},
		},
		{name: "unknown keys are ignored", raw: `{"barcode":"ABC001","vendor":"x","nested":{"a":1}}`, want: Identification{Identity: "ABC001"}},
		{name: "short barcode", raw: `{"barcode":"ABC01"}`, wantErr: "invalid tape barcode"},
		{name: "invalid character", raw: `{"identity":"ABC!01"}`, wantErr: "invalid tape barcode"},
		{name: "missing keys", raw: `{}`, wantErr: "missing identity or barcode field"},
		{name: "only facts", raw: `{"type":"LTO-5"}`, wantErr: "missing identity or barcode field"},
		{name: "null response", raw: `null`, wantErr: "missing identity or barcode field"},
		{name: "null barcode", raw: `{"barcode":null}`, wantErr: "missing identity or barcode field"},
		{name: "negative capacity", raw: `{"identity":"ABC001","capacity_bytes":-1}`, wantErr: "capacity_bytes"},
		{name: "not JSON", raw: `ABC001`, wantErr: "decode tape info failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Keep a successful empty identity distinct from incomplete probe output.
			identified, err := identifyTapeWith(t, test.raw)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, *identified)
		})
	}
}

func TestIdentifyTapeFailsWhenTheScriptFails(t *testing.T) {
	script := writeTestScript(t, "failed-read-info", "printf '{\"barcode\":\"ABC001\"}' > \"$OUT\"; exit 3")
	tapes := NewTapes(NewQueue(), nil, TapeScripts{ReadInfo: script}, t.TempDir())
	_, err := tapes.Identify(context.Background(), nil, "/dev/nst0", nil)
	require.ErrorContains(t, err, "read tape info failed")
}

func TestIdentifyLogsScriptOutputThroughTheGivenLogger(t *testing.T) {
	script := writeTestScript(t, "chatty-read-info", "echo drive-says-hello\nprintf '{\"identity\":\"ABC001\"}' > \"$OUT\"")
	tapes := NewTapes(NewQueue(), nil, TapeScripts{ReadInfo: script}, t.TempDir())
	logger, hook := logtest.NewNullLogger()
	_, err := tapes.Identify(context.Background(), nil, "/dev/nst0", logger)
	require.NoError(t, err)

	// The logging pipe drains asynchronously after the script exits.
	require.Eventually(t, func() bool {
		for _, entry := range hook.AllEntries() {
			if strings.Contains(entry.Message, "drive-says-hello") {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}

func TestInspectMediaNamesTheFailedIdentity(t *testing.T) {
	script := writeTestScript(t, "failed-inspect-read-info", "exit 3")
	tapes := NewTapes(NewQueue(), []string{"/dev/nst0"}, TapeScripts{ReadInfo: script}, t.TempDir())
	_, err := tapes.Inspect(context.Background(), "/dev/nst0")
	require.ErrorContains(t, err, "inspect Tape identity failed, ")
}

func TestIdentifyTapeNamesAMissingScript(t *testing.T) {
	// Restore identifies tar Tapes with readinfo too, so a configuration without it says what is missing.
	tapes := NewTapes(NewQueue(), nil, TapeScripts{}, t.TempDir())
	_, err := tapes.Identify(context.Background(), nil, "/dev/nst0", nil)
	require.ErrorContains(t, err, "scripts.tape.info")
}

func TestHistoricalReadInfoScriptsWorkUnchanged(t *testing.T) {
	// Execute each published adapter byte-for-byte; stand-ins replace only host/device commands.
	tests := []struct {
		name string
		path string
		info string
	}{
		{
			name: "v0.1.21",
			path: "testdata/tape-scripts/v0.1.21/readinfo",
			info: "test \"$1\" = -f && test \"$2\" = /dev/nst0 || exit 1\nprintf 'Barcode : ABC001L5\\n'\n",
		},
		{
			name: "v1.0.0-alpha.4.2",
			path: "testdata/tape-scripts/v1.0.0-alpha.4.2/readinfo",
			info: "test \"$1\" = -f && test \"$2\" = /dev/nst0 && test \"$3\" = --barcode || exit 1\nprintf 'ABC001L5\\n'\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			script, err := os.ReadFile(test.path)
			require.NoError(t, err)
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "readinfo"), script, 0o700))
			for _, name := range []string{"mt", "sleep"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\nexit 0\n"), 0o700))
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "timeout"), []byte("#!/bin/sh\nshift\nexec \"$@\"\n"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "yatm-lto-info"), []byte("#!/bin/sh\n"+test.info), 0o700))
			wrapper := writeTestScript(t, "legacy-probe", fmt.Sprintf(
				"cd %q\nexport PATH=%q:$PATH\nexec ./readinfo", root, root,
			))
			tapes := NewTapes(NewQueue(), nil, TapeScripts{ReadInfo: wrapper}, t.TempDir())
			identified, err := tapes.Identify(context.Background(), nil, "/dev/nst0", nil)
			require.NoError(t, err)
			require.Equal(t, "ABC001", identified.Identity)
		})
	}
}

func TestReadInfoScriptWaitsForExplicitBarcode(t *testing.T) {
	tests := []struct {
		name       string
		deviceData string
		emptyReads int
		expire     bool
		probeFails bool
		want       string
		wantErr    bool
	}{
		{name: "six characters", deviceData: "ABC001", want: "ABC001"},
		{name: "media suffix", deviceData: "ABC001L5", want: "ABC001L5"},
		{name: "invalid length preserved", deviceData: "ABC0017", want: "ABC0017"},
		{name: "delayed MAM", deviceData: "ABC001L5", emptyReads: 2, want: "ABC001L5"},
		{name: "unassigned barcode", want: ""},
		{name: "MAM unavailable", emptyReads: 1, expire: true, wantErr: true},
		{name: "failed probe output rejected", deviceData: "ABC001", probeFails: true, expire: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Probe stand-ins distinguish an explicit empty field from an unreadable field and command failure.
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			require.NoError(t, os.Mkdir(bin, 0o755))
			loadMarker := filepath.Join(root, "loaded")
			probeCount := filepath.Join(root, "probe-count")
			dateCount := filepath.Join(root, "date-count")
			output := filepath.Join(root, "result.json")

			writeTestScriptAt(t, filepath.Join(bin, "mt"), `
: > "$READINFO_LOAD_MARKER"
`)
			writeTestScriptAt(t, filepath.Join(bin, "timeout"), `
shift
exec "$@"
`)
			writeTestScriptAt(t, filepath.Join(bin, "sleep"), "exit 0")
			writeTestScriptAt(t, filepath.Join(bin, "date"), `
if [ "${READINFO_EXPIRE:-false}" != "true" ]; then
    exec /bin/date "$@"
fi
count=0
if [ -f "$READINFO_DATE_COUNT" ]; then
    read -r count < "$READINFO_DATE_COUNT"
fi
count=$((count + 1))
printf '%s\n' "$count" > "$READINFO_DATE_COUNT"
case "$count" in
    1|2) printf '100\n' ;;
    *) printf '160\n' ;;
esac
`)
			writeTestScriptAt(t, filepath.Join(root, "yatm-lto-info"), `
test -f "$READINFO_LOAD_MARKER"
count=0
if [ -f "$READINFO_PROBE_COUNT" ]; then
    read -r count < "$READINFO_PROBE_COUNT"
fi
count=$((count + 1))
printf '%s\n' "$count" > "$READINFO_PROBE_COUNT"
test "$3" = --json
if [ "$count" -le "$READINFO_EMPTY_READS" ]; then
    exit 1
fi
printf '{"identity":"%s","type":"LTO-5","serial_number":"S1","capacity_bytes":1500000000000}\n' "$READINFO_DEVICE_DATA"
if [ "$READINFO_PROBE_FAILS" = "true" ]; then
    exit 1
fi
`)

			// Execute the maintained adapter without waiting for its real readiness deadline.
			script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "tape", "info"))
			require.NoError(t, err)
			cmd := exec.Command(script)
			cmd.Dir = root
			cmd.Env = []string{
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"DEVICE=/dev/nst0",
				"OUT=" + output,
				"READINFO_LOAD_MARKER=" + loadMarker,
				"READINFO_PROBE_COUNT=" + probeCount,
				"READINFO_DATE_COUNT=" + dateCount,
				"READINFO_DEVICE_DATA=" + test.deviceData,
				fmt.Sprintf("READINFO_EMPTY_READS=%d", test.emptyReads),
				"READINFO_EXPIRE=" + strconv.FormatBool(test.expire),
				"READINFO_PROBE_FAILS=" + strconv.FormatBool(test.probeFails),
			}
			data, err := cmd.CombinedOutput()
			if test.wantErr {
				require.Error(t, err, string(data))
				require.NoFileExists(t, output)
				return
			}
			require.NoError(t, err, string(data))
			result, err := os.ReadFile(output)
			require.NoError(t, err)
			var info struct {
				Identity string `json:"identity"`
				Type     string `json:"type"`
			}
			require.NoError(t, json.Unmarshal(result, &info))
			require.Equal(t, test.want, info.Identity)
			require.Equal(t, "LTO-5", info.Type)
			count, err := os.ReadFile(probeCount)
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("%d\n", test.emptyReads+1), string(count))
		})
	}
}
func TestUnmountScriptWaitsForDeviceReleaseAndEject(t *testing.T) {
	// Simulate an LTFS process releasing its SG handle before the drive reports an open door.
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	fuserCount := filepath.Join(root, "fuser-count")
	fuserArguments := filepath.Join(root, "fuser-arguments")
	mtCount := filepath.Join(root, "mt-count")
	unmounted := filepath.Join(root, "unmounted")
	writeTestScriptAt(t, filepath.Join(bin, "umount"), `: > "$UNMOUNTED"`)
	writeTestScriptAt(t, filepath.Join(bin, "sleep"), `exit 0`)
	writeTestScriptAt(t, filepath.Join(bin, "fuser"), `
printf '%s\n' "$@" > "$FUSER_ARGUMENTS"
count=0
if [ -f "$FUSER_COUNT" ]; then read -r count < "$FUSER_COUNT"; fi
count=$((count + 1))
printf '%s\n' "$count" > "$FUSER_COUNT"
test "$count" -le 2
`)
	writeTestScriptAt(t, filepath.Join(bin, "mt"), `
count=0
if [ -f "$MT_COUNT" ]; then read -r count < "$MT_COUNT"; fi
count=$((count + 1))
printf '%s\n' "$count" > "$MT_COUNT"
if [ "$count" -lt 2 ]; then printf 'ONLINE\n'; else printf 'DR_OPEN\n'; fi
`)

	// Successful completion proves both post-unmount boundaries were observed.
	output, err := runUnmountTestScript(t, root, bin, []string{
		"FUSER_COUNT=" + fuserCount, "FUSER_ARGUMENTS=" + fuserArguments,
		"MT_COUNT=" + mtCount, "UNMOUNTED=" + unmounted,
	})
	require.NoError(t, err, output)
	require.FileExists(t, unmounted)
	require.Equal(t, "3\n", readTestFile(t, fuserCount))
	require.Equal(t, "-s\n/dev/sg0\n", readTestFile(t, fuserArguments))
	require.Equal(t, "2\n", readTestFile(t, mtCount))
}

func TestUnmountScriptTimesOutWhileDeviceIsBusy(t *testing.T) {
	// Advance the shared deadline immediately while the SG device remains occupied.
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	dateCount := filepath.Join(root, "date-count")
	writeTestScriptAt(t, filepath.Join(bin, "umount"), `exit 0`)
	writeTestScriptAt(t, filepath.Join(bin, "sleep"), `exit 0`)
	writeTestScriptAt(t, filepath.Join(bin, "fuser"), `exit 0`)
	writeTestScriptAt(t, filepath.Join(bin, "mt"), `printf 'ONLINE\n'`)
	writeTestScriptAt(t, filepath.Join(bin, "date"), `
count=0
if [ -f "$DATE_COUNT" ]; then read -r count < "$DATE_COUNT"; fi
count=$((count + 1))
printf '%s\n' "$count" > "$DATE_COUNT"
if [ "$count" -eq 1 ]; then printf '100\n'; else printf '700\n'; fi
`)

	// Timeout is a failed normal unmount and must remain visible to the Backend.
	output, err := runUnmountTestScript(t, root, bin, []string{"DATE_COUNT=" + dateCount})
	require.Error(t, err)
	require.Contains(t, output, "Tape device is still in use after unmount")
}

func runUnmountTestScript(t *testing.T, root, bin string, environment []string) (string, error) {
	t.Helper()

	// Resolve the Tape through a fake kernel mapping without accessing host devices or sysfs.
	kernelDevice := filepath.Join(root, "kernel device")
	require.NoError(t, os.MkdirAll(filepath.Join(kernelDevice, "scsi_generic", "sg0"), 0o755))
	writeTestScriptAt(t, filepath.Join(bin, "readlink"), `
test "$#" -eq 3 && test "$1" = -f && test "$2" = --
case "$3" in
  /dev/nst0) printf '%s\n' "$3" ;;
  /sys/class/scsi_tape/st0/device) printf '%s\n' "$KERNEL_DEVICE" ;;
  *) exit 1 ;;
esac
`)

	// Exercise the shipped unmount adapter against the simulated release and eject commands.
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "tape", "umount"))
	require.NoError(t, err)
	cmd := exec.Command(script)
	cmd.Env = append([]string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"DEVICE=/dev/nst0",
		"KERNEL_DEVICE=" + kernelDevice,
		"MOUNT_POINT=" + filepath.Join(root, "mount"),
		"WORK_DIR=" + filepath.Join(root, "tape"),
	}, environment...)
	output, runErr := cmd.CombinedOutput()
	return string(output), runErr
}

func readTestFile(t *testing.T, filename string) string {
	t.Helper()
	data, err := os.ReadFile(filename)
	require.NoError(t, err)
	return string(data)
}
