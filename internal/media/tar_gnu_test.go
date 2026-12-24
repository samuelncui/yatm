package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/stretchr/testify/require"
)

// gnuTar returns GNU tar's path, or an empty string when it is unavailable. Automatic discovery
// accepts the usual GNU names only after checking the implementation.
func gnuTar(t *testing.T) string {
	t.Helper()
	gnu := os.Getenv("YATM_GNU_TAR")
	if gnu == "" {
		for _, name := range []string{"gtar", "tar"} {
			candidate, err := exec.LookPath(name)
			if err != nil {
				continue
			}
			version, err := exec.Command(candidate, "--version").CombinedOutput()
			if err == nil && bytes.Contains(version, []byte("GNU tar")) {
				gnu = candidate
				break
			}
		}
	}
	if gnu == "" {
		return ""
	}
	version, err := exec.Command(gnu, "--version").CombinedOutput()
	if err != nil || !bytes.Contains(version, []byte("GNU tar")) {
		t.Fatalf("not GNU tar: %q, %v", version, err)
	}
	return gnu
}

func TestTarGNUExtraction(t *testing.T) {
	gnu := gnuTar(t)
	if gnu == "" {
		t.Skip("GNU tar unavailable; set YATM_GNU_TAR to run public-tool acceptance")
	}
	d := &tarTestDevice{}
	s, _ := newTarTestWriteSession(d, tarTestOptions(t, false, 4096))
	name := strings.Repeat("long/", 40) + "file"
	writeTarTestMember(t, s, name, []byte("public recovery"), map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}})
	if _, err := s.Finalize(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// Independent extraction needs only ordinary tar bytes and the public tool.
	root := t.TempDir()
	archive := filepath.Join(root, "content.tar")
	if err := os.WriteFile(archive, tarTestBytes(d), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(gnu, "--xattrs", "--same-permissions", "--no-same-owner",
		"-xf", archive, "-C", root).CombinedOutput(); err != nil {
		t.Fatalf("GNU extraction failed: %s, %v", output, err)
	}
	extracted := filepath.Join(root, filepath.FromSlash(name))
	data, err := os.ReadFile(extracted)
	if err != nil || string(data) != "public recovery" {
		t.Fatalf("GNU extracted wrong bytes: %q, %v", data, err)
	}

	// The public recovery flags preserve permissions and the original subsecond modification time.
	info, err := os.Stat(extracted)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 || !info.ModTime().Equal(tarTestInfo{}.ModTime()) {
		t.Fatalf("GNU changed metadata: mode=%o mtime=%s", info.Mode().Perm(), info.ModTime())
	}

	// GNU re-archives the extracted filesystem attrs; its PAX output proves raw empty/binary preservation.
	repacked := filepath.Join(root, "gnu.tar")
	if output, err := exec.Command(gnu, "--format=pax", "--xattrs", "--xattrs-include=*",
		"-cf", repacked, "-C", root, name).CombinedOutput(); err != nil {
		t.Fatalf("GNU rearchive failed: %s, %v", output, err)
	}
	gnuBytes, err := os.ReadFile(repacked)
	if err != nil {
		t.Fatal(err)
	}
	gnuReader := tar.NewReader(bytes.NewReader(gnuBytes))
	gnuHeader, err := gnuReader.Next()
	if err != nil {
		t.Fatal(err)
	}
	if value, exists := gnuHeader.PAXRecords["SCHILY.xattr.user.empty"]; !exists || value != "" {
		t.Fatal("GNU extraction/rearchive lost empty xattr")
	}
	if gnuHeader.PAXRecords["SCHILY.xattr.user.binary"] != string([]byte{0, '\n', 255}) {
		t.Fatal("GNU extraction/rearchive changed binary xattr")
	}

	// Our reader accepts GNU-produced PAX framing, independently of our writer's header choices, in
	// GNU's own full 10240-byte records.
	imported := &tarTestDevice{records: []tarTestRecord{{mark: true}}}
	for data := gnuBytes; len(data) > 0; {
		record := make([]byte, 10240)
		data = data[copy(record, data):]
		imported.records = append(imported.records, tarTestRecord{data: record})
	}
	imported.records = append(imported.records, tarTestRecord{mark: true})
	read, err := newTarTestReadSession(imported, tarTestOptions(t, false, 10240))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	if err := read.WalkInventory(context.Background(), func(entry *InventoryEntry) error {
		count++
		if entry.Path != name {
			t.Fatal("GNU member path changed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("GNU inventory count=%d", count)
	}

	// GNU recovers complete members before a warning-truncated tail despite its nonzero exit.
	partial := &tarTestDevice{warningAt: 1}
	write, err := newTarTestWriteSession(partial, tarTestOptions(t, false, 4096))
	if err != nil {
		t.Fatal(err)
	}
	writeTarTestMember(t, write, "before-tail", []byte("saved"), nil)
	ref, _ := write.Target("tail", 10000)
	w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "tail", size: 10000}})
	if err != nil {
		t.Fatal(err)
	}
	_, cause := w.Write(make([]byte, 10000))
	_ = w.Finish(cause)
	if _, err := write.Finalize(context.Background(), cause); err != nil {
		t.Fatal(err)
	}
	tailArchive := filepath.Join(root, "truncated.tar")
	if err := os.WriteFile(tailArchive, tarTestBytes(partial), 0600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(gnu, "-xf", tailArchive, "-C", root).CombinedOutput(); err == nil {
		t.Fatalf("GNU accepted incomplete archive without error: %s", output)
	}
	before, err := os.ReadFile(filepath.Join(root, "before-tail"))
	if err != nil || string(before) != "saved" {
		t.Fatalf("GNU failed recovery before tail: %q, %v", before, err)
	}
}

// decodeTarCopy decodes a compressed Tape file copy with its public tool, as public-tool recovery does,
// and returns the decoded copy's path and the tool's exit error.
func decodeTarCopy(t *testing.T, tool, copied string) (string, error) {
	t.Helper()
	decoded := strings.TrimSuffix(copied, ".tar") + ".decoded.tar"
	output, err := os.OpenFile(decoded, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	defer output.Close()
	cmd := exec.Command(tool, "-d", "-c", "-q", copied)
	cmd.Stdout = output
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return decoded, errors.Join(err, errors.New(stderr.String()))
	}
	return decoded, nil
}

func TestTarCompressedPublicRecovery(t *testing.T) {
	gnu := gnuTar(t)
	for _, tc := range []struct {
		algorithm compression.Algorithm
		tool      string
	}{{compression.Zstd, "zstd"}, {compression.LZ4, "lz4"}} {
		t.Run(tc.tool, func(t *testing.T) {
			tool, err := exec.LookPath(tc.tool)
			if err != nil {
				t.Skipf("%s unavailable; install its CLI to run compressed-copy recovery", tc.tool)
			}

			// A complete compressed Tape file decodes to an ordinary PAX tar holding every member.
			d := &tarTestDevice{}
			s, err := newTarTestWriteSession(d, tarCompressedOptions(t, false, 4096, tc.algorithm))
			require.NoError(t, err)
			name := strings.Repeat("long/", 40) + "notes.txt"
			contents := map[string][]byte{name: tarTestText(50000, 90), "photo.jpg": randomTarBytes(9000, 91), "small.txt": []byte("small")}
			for _, member := range []string{name, "photo.jpg", "small.txt"} {
				writeTarTestMember(t, s, member, contents[member], nil)
			}
			_, err = s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			root := t.TempDir()
			copied := filepath.Join(root, "archive-1.tar")
			require.NoError(t, os.WriteFile(copied, tarTestBytes(d), 0600))
			decoded, err := decodeTarCopy(t, tool, copied)
			require.NoError(t, err)
			plain, err := os.ReadFile(decoded)
			require.NoError(t, err)
			reader := tar.NewReader(bytes.NewReader(plain))
			for range contents {
				header, err := reader.Next()
				require.NoError(t, err)
				data, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.Equal(t, contents[header.Name], data)
			}
			_, err = reader.Next()
			require.ErrorIs(t, err, io.EOF)
			if gnu != "" {
				output := filepath.Join(root, "output-1")
				require.NoError(t, os.Mkdir(output, 0700))
				if out, err := exec.Command(gnu, "--xattrs", "--same-permissions", "--no-same-owner",
					"--extract", "--file="+decoded, "--directory="+output).CombinedOutput(); err != nil {
					t.Fatalf("GNU extraction failed: %s, %v", out, err)
				}
				for member, data := range contents {
					extracted := filepath.Join(output, filepath.FromSlash(member))
					actual, err := os.ReadFile(extracted)
					require.NoError(t, err)
					require.Equal(t, data, actual)
					info, err := os.Stat(extracted)
					require.NoError(t, err)
					require.Equal(t, os.FileMode(0640), info.Mode().Perm())
					require.True(t, info.ModTime().Equal(tarTestInfo{}.ModTime()))
				}
			}

			// A Tape file cut at early warning ends inside a frame: the decoder fails after writing the
			// complete frames, which still hold the members before the tail and may hold part of it.
			partial := &tarTestDevice{warningAt: 3}
			write, err := newTarTestWriteSession(partial, tarCompressedOptions(t, false, 4096, tc.algorithm))
			require.NoError(t, err)
			writeTarTestMember(t, write, "before-tail", tarTestText(6000, 92), nil)
			ref, err := write.Target("tail", 100000)
			require.NoError(t, err)
			w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "tail", size: 100000}})
			require.NoError(t, err)
			_, cause := w.Write(randomTarBytes(100000, 93))
			cause = errors.Join(cause, w.Finish(cause))
			result, err := write.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
			truncated := filepath.Join(root, "archive-2.tar")
			require.NoError(t, os.WriteFile(truncated, tarTestBytes(partial), 0600))
			decoded, err = decodeTarCopy(t, tool, truncated)
			require.Error(t, err, "the decoder reports the truncated last frame")
			plain, err = os.ReadFile(decoded)
			require.NoError(t, err)
			reader = tar.NewReader(bytes.NewReader(plain))
			header, err := reader.Next()
			require.NoError(t, err)
			require.Equal(t, "before-tail", header.Name)
			data, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.Equal(t, tarTestText(6000, 92), data)
			if gnu != "" {
				// GNU reports a truncated tail; a copy that ends before the tail extracts without it.
				output := filepath.Join(root, "output-2")
				require.NoError(t, os.Mkdir(output, 0700))
				out, extractErr := exec.Command(gnu, "--extract", "--file="+decoded, "--directory="+output).CombinedOutput()
				before, err := os.ReadFile(filepath.Join(output, "before-tail"))
				require.NoError(t, err)
				require.Equal(t, tarTestText(6000, 92), before)
				if extractErr == nil {
					_, err := os.Lstat(filepath.Join(output, "tail"))
					require.ErrorIs(t, err, os.ErrNotExist, "GNU extracted the unpublished tail without an error: %s", out)
				}
			}
		})
	}
}

func TestTarGNUExtractionOfVoidedMember(t *testing.T) {
	gnu := gnuTar(t)
	if gnu == "" {
		t.Skip("GNU tar unavailable; set YATM_GNU_TAR to run public-tool acceptance")
	}
	sourceErr := fmt.Errorf("%w, %w", transfer.ErrSourceRead, syscall.EIO)
	for _, tc := range []struct {
		name    string
		options TarSessionOptions
		decoder string
	}{
		{"plain", tarTestOptions(t, false, 4096), ""},
		{"zstd", tarCompressedOptions(t, false, 4096, compression.Zstd), "zstd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decoder := ""
			if tc.decoder != "" {
				var err error
				if decoder, err = exec.LookPath(tc.decoder); err != nil {
					t.Skipf("%s unavailable; install its CLI to run compressed-copy recovery", tc.decoder)
				}
			}

			// A source failure voids the middle member; the members around it are complete.
			d := &tarTestDevice{}
			s, err := newTarTestWriteSession(d, tc.options)
			require.NoError(t, err)
			writeTarTestMember(t, s, "before", []byte("before"), nil)
			ref, err := s.Target("dir/bad", 3000)
			require.NoError(t, err)
			w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "bad", size: 3000}})
			require.NoError(t, err)
			_, err = w.Write(bytes.Repeat([]byte("x"), 1000))
			require.NoError(t, err)
			require.ErrorIs(t, w.Finish(sourceErr), transfer.ErrMemberSettled)
			writeTarTestMember(t, s, "after", []byte("after"), nil)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			require.NoError(t, result.Stop)

			root := t.TempDir()
			archive := filepath.Join(root, "archive-1.tar")
			require.NoError(t, os.WriteFile(archive, tarTestBytes(d), 0600))
			if decoder != "" {
				archive, err = decodeTarCopy(t, decoder, archive)
				require.NoError(t, err)
			}
			run := func(args ...string) (string, string) {
				cmd := exec.Command(gnu, args...)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				require.NoError(t, cmd.Run(), stderr.String())
				return stdout.String(), stderr.String()
			}
			prefix := ""

			// GNU tar warns about the marker's keyword and lists the name twice, the second time with size zero.
			listing, warning := run("--list", "--verbose", "--file="+archive)
			require.Contains(t, warning, "YATM.void")
			var members []string
			for _, line := range strings.Split(strings.TrimSpace(listing), "\n") {
				fields := strings.Fields(line)
				members = append(members, fields[2]+" "+fields[len(fields)-1])
			}
			require.Equal(t, []string{"6 " + prefix + "before", "3000 " + prefix + "dir/bad", "0 " + prefix + "dir/bad", "5 " + prefix + "after"}, members)

			// GNU tar extraction replaces the padded file with the marker's empty file and
			// extracts the members around it normally.
			output := filepath.Join(root, "output")
			require.NoError(t, os.Mkdir(output, 0700))
			_, warning = run("--extract", "--file="+archive, "--directory="+output, "--same-permissions", "--no-same-owner", "--xattrs")
			require.Contains(t, warning, "YATM.void")
			for name, data := range map[string]string{"before": "before", "dir/bad": "", "after": "after"} {
				extracted := filepath.Join(output, filepath.FromSlash(prefix+name))
				actual, err := os.ReadFile(extracted)
				require.NoError(t, err)
				require.Equal(t, data, string(actual), name)
				info, err := os.Stat(extracted)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0640), info.Mode().Perm(), name)
				require.True(t, info.ModTime().Equal(tarTestInfo{}.ModTime()), name)
			}

			// An option that keeps existing files leaves the padded file instead, without an error.
			kept := filepath.Join(root, "kept")
			require.NoError(t, os.Mkdir(kept, 0700))
			run("--extract", "--skip-old-files", "--file="+archive, "--directory="+kept)
			padded, err := os.ReadFile(filepath.Join(kept, filepath.FromSlash(prefix+"dir/bad")))
			require.NoError(t, err)
			require.Equal(t, append(bytes.Repeat([]byte("x"), 1000), make([]byte, 2000)...), padded)
		})
	}
}
