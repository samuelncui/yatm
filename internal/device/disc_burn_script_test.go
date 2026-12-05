package device

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/samuelncui/yatm/internal/device/disc"
	"github.com/stretchr/testify/require"
)

// awkwardBurnEntries are files whose names a path list must carry: spaces, non-ASCII characters, a
// newline, a tab, a carriage return, backslashes, quotes, pattern characters and a leading dash.
var awkwardBurnEntries = []string{
	"dir/a b.txt", "名前/日本語 ファイル.txt", "new\nline", "tab\there\rcr", `back\slash\n`, "quote\"s'e=f", "st*ar[1]", "-dash",
}

// writeBurnSources creates one file per awkward name on disk, whose own names are awkward too, and
// returns the path list that maps the disc names to them.
func writeBurnSources(t *testing.T) (list string, entries []disc.PathListEntry) {
	t.Helper()
	root := t.TempDir()
	for _, name := range awkwardBurnEntries {
		source := filepath.Join(root, strings.ReplaceAll(name, "/", "_"))
		require.NoError(t, os.WriteFile(source, []byte("content "+name), 0o644))
		entries = append(entries, disc.PathListEntry{DiscPath: name, Source: source})
	}
	list = filepath.Join(t.TempDir(), "list")
	file, err := os.Create(list)
	require.NoError(t, err)
	require.NoError(t, disc.WritePathList(file, entries))
	require.NoError(t, file.Close())
	return list, entries
}

func runBundledBurn(t *testing.T, path, list, device string) []byte {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "disc", "burn"))
	require.NoError(t, err)
	cmd := exec.Command(script)
	cmd.Env = []string{
		"PATH=" + path, "DEVICE=" + device, "FILE_LIST=" + list, "MEDIA_NAME=Family 2024", "MEDIA_IDENTITY=2024-03-04-05-06-07-08",
		"TMPDIR=" + t.TempDir(),
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	return output
}

func TestBundledDiscBurnScriptMapsEachListedFile(t *testing.T) {
	// xorriso is a stand-in that keeps its arguments and the command file it was told to read.
	bin := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	record := t.TempDir()
	writeTestScriptAt(t, filepath.Join(bin, "xorriso"), `record='`+record+`'
printf '%s\n' "$@" > "$record/args"
while [ $# -gt 0 ]; do
	if [ "$1" = -options_from_file ]; then cp "$2" "$record/commands"; fi
	shift
done`)
	list, _ := writeBurnSources(t)
	runBundledBurn(t, bin+":/usr/bin:/bin", list, "/dev/sr0")

	args, err := os.ReadFile(filepath.Join(record, "args"))
	require.NoError(t, err)
	got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n")
	for _, want := range []string{"-outdev", "/dev/sr0", "-volid", "Family 2024", "-volume_date", "uuid", "2024030405060708", "-joliet", "on", "-close", "-commit"} {
		require.Contains(t, got, want)
	}

	// Each list line becomes one -map command, and the escapes xorriso reads in double quotes are the
	// list's own, with a double quote written as \x22.
	commands, err := os.ReadFile(filepath.Join(record, "commands"))
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(string(commands), "\n"), "\n")
	require.Len(t, lines, len(awkwardBurnEntries))
	for _, line := range lines {
		require.True(t, strings.HasPrefix(line, `-map "`), line)
	}
	require.True(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, `" "new\nline"`) }), "a newline is the escape \\n")
	require.True(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, `" "tab\there\rcr"`) }))
	require.True(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, `" "back\\slash\\n"`) }))
	require.True(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, `" "quote\x22s'e=f"`) }), "a double quote is \\x22")
	require.True(t, slices.ContainsFunc(lines, func(line string) bool { return strings.HasSuffix(line, `" "名前/日本語 ファイル.txt"`) }))
}

func TestBundledDiscBurnScriptFailsWithXorriso(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	writeTestScriptAt(t, filepath.Join(bin, "xorriso"), "exit 32")
	list, _ := writeBurnSources(t)
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "disc", "burn"))
	require.NoError(t, err)
	cmd := exec.Command(script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "DEVICE=/dev/sr0", "FILE_LIST=" + list, "MEDIA_NAME=x", "MEDIA_IDENTITY=2024-03-04-05-06-07-08", "TMPDIR=" + t.TempDir()}
	require.Error(t, cmd.Run())
}

func TestBundledDiscBurnScriptBurnsAwkwardNamesWithXorriso(t *testing.T) {
	xorriso, err := exec.LookPath("xorriso")
	if err != nil {
		t.Skip("xorriso is not installed")
	}
	// The burn writes into an image file, which xorriso treats like a blank disc.
	list, entries := writeBurnSources(t)
	image := filepath.Join(t.TempDir(), "disc.img")
	runBundledBurn(t, filepath.Dir(xorriso)+":/usr/bin:/bin", list, image)

	// The image holds each file under its awkward name with the source's bytes.
	extracted := t.TempDir()
	output, err := exec.Command(xorriso, "-indev", image, "-osirrox", "on", "-extract", "/", extracted).CombinedOutput()
	require.NoError(t, err, string(output))
	for _, entry := range entries {
		content, err := os.ReadFile(filepath.Join(extracted, filepath.FromSlash(entry.DiscPath)))
		require.NoError(t, err, entry.DiscPath)
		require.Equal(t, "content "+entry.DiscPath, string(content))
	}
}
