package framedtar

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

// publicTar is one public tar implementation and how to run it.
type publicTar struct {
	name    string
	command []string // the program and its fixed arguments
	list    []string
	extract []string
	// basic marks a tar that keeps whole seconds and may print other than ASCII names its own way.
	basic bool
}

// publicTars returns the implementations to test, each without a command when it is not installed.
func publicTars(t *testing.T) []publicTar {
	t.Helper()
	find := func(version string, names ...string) []string {
		for _, name := range names {
			if program, err := exec.LookPath(name); err == nil {
				output, err := exec.Command(program, "--version").CombinedOutput()
				if err == nil && bytes.Contains(output, []byte(version)) {
					t.Logf("%s: %s", name, strings.SplitN(string(output), "\n", 2)[0])
					return []string{program}
				}
			}
		}
		return nil
	}
	gnu := []string{"gtar", "tar"}
	if name := os.Getenv("YATM_GNU_TAR"); name != "" {
		gnu = []string{name}
	}
	tars := []publicTar{
		{name: "GNU tar", command: find("GNU tar", gnu...), list: []string{"--quoting-style=literal", "-tf", "-"},
			extract: []string{"--no-same-owner", "-xpf", "-", "-C"}},
		{name: "bsdtar", command: find("bsdtar", "bsdtar", "tar"), list: []string{"-tf", "-"},
			extract: []string{"--no-same-owner", "-xpf", "-", "-C"}},
		{name: "busybox tar", list: []string{"-tf", "-"}, extract: []string{"-xpof", "-", "-C"}, basic: true},
	}
	if program, err := exec.LookPath("busybox"); err == nil {
		output, _ := exec.Command(program).CombinedOutput()
		t.Logf("busybox: %s", strings.SplitN(string(output), "\n", 2)[0])
		tars[2].command = []string{program, "tar"}
	}
	return tars
}

// pipe runs `decoder -dc | tar args` over an object, as public recovery does, and returns tar's output.
// Both must succeed without a message.
func pipe(t *testing.T, object []byte, decoder string, tar []string) string {
	t.Helper()
	locale := "LC_ALL=C.UTF-8"
	if runtime.GOOS == "darwin" {
		locale = "LC_ALL=en_US.UTF-8"
	}
	var stdout, tarMessages, decoderMessages bytes.Buffer
	decode := exec.Command(decoder, "-dc")
	decode.Stdin, decode.Stderr = bytes.NewReader(object), &decoderMessages
	read := exec.Command(tar[0], tar[1:]...)
	read.Env = append(os.Environ(), locale)
	read.Stdout, read.Stderr = &stdout, &tarMessages
	var err error
	read.Stdin, err = decode.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, read.Start())
	decodeErr := decode.Run()
	require.NoError(t, read.Wait(), tarMessages.String())
	require.NoError(t, decodeErr, decoderMessages.String())
	require.Empty(t, decoderMessages.String())
	require.Empty(t, tarMessages.String())
	return stdout.String()
}

// lookDecoder returns the public decoder of an algorithm, or skips the test.
func lookDecoder(t *testing.T, algorithm compression.Algorithm) string {
	t.Helper()
	decoder, err := exec.LookPath(string(algorithm))
	if err != nil {
		t.Skipf("%s is not installed; install its CLI to check public recovery", algorithm)
	}
	return decoder
}

func TestPublicTools(t *testing.T) {
	// The long name has no letter that macOS tar would decompose.
	long := strings.Repeat("归档目录/", 12) + "очень длинное имя " + strings.Repeat("磁带", 30) + ".txt"
	files := []testFile{
		{name: "empty"},
		{name: "dir/small.txt", data: text(100, 1), mode: 0o600},
		{name: "dir/large.log", data: text(2*mib+5000, 2), mode: 0o755},
		{name: "photo.jpg", data: text(mib+5000, 3), mode: 0o444},
		{name: "bad.jpg", data: text(2*mib, 4), void: true, readable: mib + 77},
		{name: "bad.log", data: text(2*mib, 5), void: true},
		{name: long, data: text(5000, 6)},
		{name: "last", data: text(512, 7)},
	}
	tars := publicTars(t)
	for _, format := range frameFormats {
		// The object ends in the skippable frames that fill a record.
		options := testOptions(format.algorithm, format.enabled, mib)
		object, _ := writeObject(t, options, files)
		object = compression.AppendPadding(compression.AppendPadding(object, 4096), compression.MinPaddingBytes)
		withXattrs, _ := writeObject(t, options, []testFile{
			{name: "a", data: text(100, 1), xattrs: map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}}}, {name: "b"}})
		for _, tar := range tars {
			t.Run(format.name+"/"+tar.name, func(t *testing.T) {
				if tar.command == nil {
					t.Skipf("%s is not installed; install it to check public recovery", tar.name)
				}
				decoder := lookDecoder(t, format.algorithm)

				// The listing names every file once and nothing else.
				var names []string
				for _, file := range files {
					names = append(names, file.name)
				}
				listed := strings.Split(strings.TrimSpace(pipe(t, object, decoder, slices.Concat(tar.command, tar.list))), "\n")
				if tar.basic {
					require.Len(t, listed, len(names))
					i := slices.Index(names, long)
					names, listed = slices.Delete(names, i, i+1), slices.Delete(listed, i, i+1)
				}
				require.Equal(t, names, listed)
				require.Equal(t, "a\nb\n", pipe(t, withXattrs, decoder, slices.Concat(tar.command, tar.list)))

				// The extracted tree holds the files with their content, mode and time, their directories and
				// nothing else.
				root := t.TempDir()
				require.Empty(t, pipe(t, object, decoder, slices.Concat(tar.command, tar.extract, []string{root})))
				want := map[string]string{}
				for _, file := range files {
					mtime := testTime
					if tar.basic {
						mtime = mtime.Truncate(time.Second)
					}
					want[file.name] = fmt.Sprintf("%v %d", file.header().Info.Mode(), mtime.UnixNano())
					for dir := path.Dir(file.name); dir != "."; dir = path.Dir(dir) {
						want[dir] = "directory"
					}
				}
				got := map[string]string{}
				require.NoError(t, filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
					if err != nil || name == root {
						return err
					}
					info, err := entry.Info()
					if err != nil {
						return err
					}
					relative, err := filepath.Rel(root, name)
					got[filepath.ToSlash(relative)] = "directory"
					if !entry.IsDir() {
						got[filepath.ToSlash(relative)] = fmt.Sprintf("%v %d", info.Mode(), info.ModTime().UnixNano())
					}
					return err
				}))
				require.Equal(t, want, got)
				for _, file := range files {
					data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file.name)))
					require.NoError(t, err)
					require.True(t, bytes.Equal(file.content(), data), file.name)
				}
			})
		}
	}
}

func TestPublicToolLargestFrame(t *testing.T) {
	if testing.Short() {
		t.Skip("a 128 MiB frame takes too long for a short run")
	}
	decoder := lookDecoder(t, compression.Zstd)

	// One full 128 MiB frame and its rest.
	const size = compression.MaxFrameBytes + 5000
	pattern := text(mib, 1)
	options := testOptions(compression.Zstd, true, compression.MaxFrameBytes)
	options.Stream.Workers = 1
	object := filepath.Join(t.TempDir(), "object.tar.zst")
	dst, err := os.Create(object)
	require.NoError(t, err)
	defer dst.Close()
	w := NewWriter(dst, options)
	header := Header{Name: "large.log", Info: testInfo{size: size, mode: 0o600, mtime: testTime}}
	m, err := w.Open(header, nil)
	require.NoError(t, err)
	_, err = io.Copy(m, io.LimitReader(repeat(pattern), size))
	require.NoError(t, err)
	require.NoError(t, m.Finish(nil))
	require.NoError(t, w.Close())

	// `zstd -d` decodes it without a window option.
	var messages bytes.Buffer
	decode := exec.Command(decoder, "-d", "-c", object)
	decode.Stderr = &messages
	plain, err := decode.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, decode.Start())
	encoded, err := encodeHeader(header)
	require.NoError(t, err)
	head := make([]byte, len(encoded))
	_, err = io.ReadFull(plain, head)
	require.NoError(t, err)
	require.Equal(t, encoded, head)
	requireSame(t, io.LimitReader(repeat(pattern), size), io.LimitReader(plain, size))
	_, err = io.Copy(io.Discard, plain)
	require.NoError(t, err)
	require.NoError(t, decode.Wait(), messages.String())
	require.Empty(t, messages.String())
}
