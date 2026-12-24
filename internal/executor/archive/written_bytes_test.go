//go:build linux || darwin

package archive_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

// writtenBytesGolden records what an Archive of the fixture leaves on each Media kind: the framed PAX tar
// of a Tape and the files of a Volume and a Disc. A changed line is a change of the format on that Media.
const writtenBytesGolden = "testdata/written_bytes.golden"

// TestArchiveWrittenBytesMatchGolden archives one deterministic fixture and requires the SHA-256 of
// every record and filemark of a tar Tape, of every file and signature entry on a Volume, and of the
// Disc staging directory and path list the burn script receives to be the recorded ones. The values
// are Linux ones: macOS adds a machine-specific attribute to every new file, which the copies carry.
// YATM_WRITTEN_BYTES_OUT writes what this run observed to a file instead of comparing it, on either
// platform, to compare two builds on one machine.
func TestArchiveWrittenBytesMatchGolden(t *testing.T) {
	output := os.Getenv("YATM_WRITTEN_BYTES_OUT")
	if output == "" && runtime.GOOS != "linux" {
		t.Skip("the golden bytes are Linux ones; set YATM_WRITTEN_BYTES_OUT to compare two builds here")
	}
	source := writeGoldenSource(t)

	// Write the fixture to every Media kind under every write Compression choice.
	var observed strings.Builder
	for _, algorithm := range []string{"off", "zstd", "lz4"} {
		for _, mode := range []entity.TapeRecordMode{
			entity.TapeRecordMode_TAPE_RECORD_MODE_VARIABLE, entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED,
		} {
			name := "tar/" + algorithm + "/" + strings.ToLower(strings.TrimPrefix(mode.String(), "TAPE_RECORD_MODE_"))
			group := newTransferGroup(t, "tar", source, algorithm)
			format := entity.TapeDefaultTarFormat()
			format.RecordMode = mode.Enum()
			// A smaller fixed record also shows that the requested mode reached the cartridge.
			if mode == entity.TapeRecordMode_TAPE_RECORD_MODE_FIXED {
				format.RecordBytes = proto.Uint32(64 << 10)
			}
			group.writeGolden(t, &entity.ArchiveMediaTarget{
				Kind: entity.MediaKind_MEDIA_KIND_TAPE, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
				Identity: "ABC001", Profile: entity.NewTapeProfile(format, ""),
			})
			observeRecords(&observed, name, group)
		}

		group := newTransferGroup(t, "volume", source, algorithm)
		group.writeGolden(t, &entity.ArchiveMediaTarget{
			Kind: entity.MediaKind_MEDIA_KIND_VOLUME, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_APPEND,
		})
		observeTree(t, &observed, "volume/"+algorithm, group.volumeDir)

		for _, readBack := range []bool{false, true} {
			group := newTransferGroup(t, "disc", source, algorithm)
			group.writeGolden(t, &entity.ArchiveMediaTarget{
				Kind: entity.MediaKind_MEDIA_KIND_DISC, Mode: entity.ArchiveWriteMode_ARCHIVE_WRITE_MODE_FORMAT,
				ReadBack: proto.Bool(readBack),
			})
			observeDisc(t, &observed, fmt.Sprintf("disc/%s/readback=%t", algorithm, readBack), group)
		}
	}

	if output != "" {
		require.NoError(t, os.WriteFile(output, []byte(observed.String()), 0o644))
		return
	}
	golden, err := os.ReadFile(writtenBytesGolden)
	require.NoError(t, err)
	require.Equal(t, string(golden), observed.String())
}

// writeGoldenSource writes the fixture with fixed content, modes, attributes and nanosecond mtimes.
func writeGoldenSource(t *testing.T) *transferSource {
	t.Helper()
	root := realDir(t, t.TempDir())
	source := &transferSource{transferScale: transferScale{name: "golden"}, root: root}
	long := path.Join(strings.Repeat("归档资料目录", 6), strings.Repeat("深层子目录", 7), strings.Repeat("很长的文件名", 9)+".txt")

	// repeated is compressible content of size bytes; mixed alternates it with seeded random blocks.
	repeated := func(size int) []byte { return bytes.Repeat(transferText, size/len(transferText)+1)[:size] }
	files := []struct {
		name    string
		content []byte
		mixed   int64
		mode    os.FileMode
		xattrs  map[string][]byte
	}{
		{name: "empty.bin", mode: 0o644},
		{name: "one.bin", content: []byte{0x5a}, mode: 0o600},
		{name: "size-511.bin", content: repeated(511), mode: 0o644},
		{name: "size-512.bin", content: repeated(512), mode: 0o644},
		{name: "size-513.bin", content: repeated(513), mode: 0o644},
		{name: "text-3m.txt", content: repeated(3 << 20), mode: 0o644},
		{name: "mixed-21m.dat", mixed: 21<<20 + 123, mode: 0o644},
		{name: long, content: repeated(8 << 10), mode: 0o644},
		{name: "attributes.txt", content: repeated(5 << 10), mode: 0o640, xattrs: map[string][]byte{
			"user.golden.first": []byte("value"), "user.golden.second": {0, 1, 2, 0xff},
		}},
		{name: "setuid.sh", content: repeated(700), mode: 0o755 | os.ModeSetuid},
		{name: "setgid.sh", content: repeated(6 << 10), mode: 0o750 | os.ModeSetgid},
		{name: "sticky.bin", content: repeated(900), mode: 0o644 | os.ModeSticky},
		{name: "readonly.txt", content: repeated(4 << 10), mode: 0o444},
	}
	for i, file := range files {
		filename := filepath.Join(root, source.name, filepath.FromSlash(file.name))
		require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		if file.mixed != 0 {
			_, err := writeTransferFile(filename, file.name, file.mixed)
			require.NoError(t, err)
		} else {
			require.NoError(t, os.WriteFile(filename, file.content, 0o600))
		}
		for name, value := range file.xattrs {
			require.NoError(t, unix.Setxattr(filename, name, value, 0))
		}
		require.NoError(t, os.Chmod(filename, file.mode))
		info, err := os.Lstat(filename)
		require.NoError(t, err)
		require.Equal(t, file.mode, info.Mode(), "the filesystem must keep the fixture mode, path=%q", file.name)
		mtime := time.Unix(1_600_000_000+int64(i)*3601, 123_456_789+int64(i))
		require.NoError(t, os.Chtimes(filename, mtime, mtime))
		source.count++
	}
	return source
}

// writeGolden archives the fixture to the group's stand-in device as target describes.
func (g *transferGroup) writeGolden(t *testing.T, target *entity.ArchiveMediaTarget) {
	t.Helper()
	target.Device, target.Name, target.Compression = g.device, "Golden", g.compression
	id := g.prepareArchive(t)
	_, err := g.archives.WriteMedia(t.Context(), &entity.WriteArchiveMediaRequest{Id: id, Target: target})
	require.NoError(t, err)
	g.waitJob(t, id, jobCompleted)
}

// observeRecords adds the cartridge's records and filemarks, each with its length, in order.
func observeRecords(out *strings.Builder, name string, g *transferGroup) {
	hash := sha256.New()
	var marks, size int
	for _, record := range g.drive.Records {
		header := [5]byte{}
		if record.Mark {
			header[0], marks = 1, marks+1
		}
		binary.BigEndian.PutUint32(header[1:], uint32(len(record.Data)))
		hash.Write(header[:])
		hash.Write(record.Data)
		size += len(record.Data)
	}
	fmt.Fprintf(out, "%s records=%d filemarks=%d bytes=%d sha256=%x\n",
		name, len(g.drive.Records)-marks, marks, size, hash.Sum(nil))
}

// observeTree adds every file under root: its bytes, mode, mtime and extended attributes.
func observeTree(t *testing.T, out *strings.Builder, name, root string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		require.NoError(t, err)
		sum, err := hashFile(filename)
		require.NoError(t, err)
		relative, err := filepath.Rel(root, filename)
		require.NoError(t, err)
		fmt.Fprintf(out, "%s %q mode=%s size=%d mtime_ns=%d sha256=%x%s\n",
			name, filepath.ToSlash(relative), info.Mode(), info.Size(), info.ModTime().UnixNano(), sum, observeXattrs(t, filename))
		return nil
	}))
}

// observeXattrs lists a file's extended attributes by name, except the one macOS adds by itself.
func observeXattrs(t *testing.T, filename string) string {
	t.Helper()
	buffer := make([]byte, 4096)
	n, err := unix.Listxattr(filename, buffer)
	require.NoError(t, err)
	names := strings.FieldsFunc(string(buffer[:n]), func(r rune) bool { return r == 0 })
	slices.Sort(names)
	var out strings.Builder
	for _, name := range names {
		if name == "com.apple.provenance" {
			continue
		}
		value := make([]byte, 4096)
		n, err := unix.Getxattr(filename, name, value)
		require.NoError(t, err)
		fmt.Fprintf(&out, " %s=%x", name, value[:n])
	}
	return out.String()
}

// observeDisc adds the copy the burn stand-in took of the staging directory: the staged copies and the
// path list, with the run's temporary directories replaced by fixed names.
func observeDisc(t *testing.T, out *strings.Builder, name string, g *transferGroup) {
	t.Helper()
	root := filepath.Dir(g.device)
	staging := filepath.Join(root, "staging")
	if _, err := os.Stat(filepath.Join(staging, "files")); err == nil {
		observeTree(t, out, name+" staged", filepath.Join(staging, "files"))
	}
	entries, err := os.ReadDir(staging)
	require.NoError(t, err)
	for _, entry := range entries {
		fmt.Fprintf(out, "%s staging entry %q dir=%t\n", name, entry.Name(), entry.IsDir())
	}
	list, err := os.ReadFile(filepath.Join(staging, "path-list"))
	require.NoError(t, err)
	original, err := os.ReadFile(filepath.Join(root, "staging.path"))
	require.NoError(t, err)
	text := strings.ReplaceAll(string(list), strings.TrimSpace(string(original)), "$STAGING")
	text = strings.ReplaceAll(text, g.source.root, "$SOURCE")
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\n"), "\n") {
		fmt.Fprintf(out, "%s path-list %q\n", name, line)
	}
}
