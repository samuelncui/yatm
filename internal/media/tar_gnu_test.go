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

// decodeTarCopy decodes a Tape file copy with its public tool, as public-tool recovery does, and returns the decoded copy's path and the tool's exit error.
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

// tarRecoveryTool returns the public decoder of a write's frames, or skips the test.
func tarRecoveryTool(t *testing.T, algorithm compression.Algorithm) string {
	t.Helper()
	name := "zstd"
	if algorithm == compression.LZ4 {
		name = "lz4"
	}
	tool, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s unavailable; install its CLI to run public-tool recovery", name)
	}
	return tool
}

func TestTarPublicRecovery(t *testing.T) {
	gnu := gnuTar(t)
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			tool := tarRecoveryTool(t, algorithm)

			// The public tool decodes a complete Tape file, its last skippable frame included, to an ordinary PAX
			// tar holding every member.
			d := &tarTestDevice{}
			s, err := newTarTestWriteSession(d, tarChoiceOptions(t, false, 4096, algorithm))
			require.NoError(t, err)
			name := strings.Repeat("long/", 40) + "notes.txt"
			contents := map[string][]byte{name: tarTestText(50000, 90), "photo.jpg": randomTarBytes(9000, 91), "small.txt": []byte("small")}
			attrs := map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', 255}}
			for _, member := range []string{name, "photo.jpg", "small.txt"} {
				writeTarTestMember(t, s, member, contents[member], attrs)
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
			members := tarPlainMembers(t, plain)
			require.Len(t, members, len(contents))
			for _, member := range members {
				require.Equal(t, contents[member.name], member.data)
			}
			if gnu != "" {
				output := filepath.Join(root, "output-1")
				require.NoError(t, os.Mkdir(output, 0700))
				out, err := exec.Command(gnu, "--xattrs", "--same-permissions", "--no-same-owner",
					"--extract", "--file="+decoded, "--directory="+output).CombinedOutput()
				if err != nil {
					t.Fatalf("GNU extraction failed: %s, %v", out, err)
				}
				require.Empty(t, string(out), "the trailers cause no warning")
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

				// GNU re-archives the extracted filesystem attrs; its PAX output proves raw empty/binary preservation.
				repacked := filepath.Join(root, "gnu.tar")
				if out, err := exec.Command(gnu, "--format=pax", "--xattrs", "--xattrs-include=*",
					"-cf", repacked, "-C", output, name).CombinedOutput(); err != nil {
					t.Fatalf("GNU rearchive failed: %s, %v", out, err)
				}
				gnuBytes, err := os.ReadFile(repacked)
				require.NoError(t, err)
				header, err := tar.NewReader(bytes.NewReader(gnuBytes)).Next()
				require.NoError(t, err)
				for key, value := range attrs {
					actual, exists := header.PAXRecords["SCHILY.xattr."+key]
					require.True(t, exists, key)
					require.Equal(t, string(value), actual)
				}
			}

			// A Tape file cut at early warning ends inside a frame: the decoder fails after writing the
			// complete frames, which still hold the members before the tail and may hold part of it.
			partial := &tarTestDevice{warningAt: 3}
			if algorithm == "" {
				partial.warningAt = 4 // a Raw member of 6000 bytes takes two and a half records
			}
			write, err := newTarTestWriteSession(partial, tarChoiceOptions(t, false, 4096, algorithm))
			require.NoError(t, err)
			writeTarTestMember(t, write, "before-tail", tarTestText(6000, 92), nil)
			_, w, err := openTarTestMember(t, context.Background(), write, "tail", 100000)
			require.NoError(t, err)
			_, cause := writeContent(w, randomTarBytes(100000, 93))
			cause = errors.Join(cause, w.Finish(nil, cause))
			result, err := write.Finalize(context.Background(), cause)
			require.NoError(t, err)
			require.ErrorIs(t, result.Stop, ErrTargetNoSpace)
			truncated := filepath.Join(root, "archive-2.tar")
			require.NoError(t, os.WriteFile(truncated, tarTestBytes(partial), 0600))
			decoded, err = decodeTarCopy(t, tool, truncated)
			require.Error(t, err, "the decoder reports the truncated last frame")
			plain, err = os.ReadFile(decoded)
			require.NoError(t, err)
			reader := tar.NewReader(bytes.NewReader(plain))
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
	for _, algorithm := range tarTestChoices {
		t.Run(tarChoiceName(algorithm), func(t *testing.T) {
			tool := tarRecoveryTool(t, algorithm)

			// A source failure voids the middle member; the members around it are complete.
			d := &tarTestDevice{}
			s, err := newTarTestWriteSession(d, tarChoiceOptions(t, false, 4096, algorithm))
			require.NoError(t, err)
			writeTarTestMember(t, s, "before", []byte("before"), nil)
			ref, err := s.Target("dir/bad", 3000)
			require.NoError(t, err)
			w, err := ref.Content.Open(context.Background(), transfer.ContentMetadata{Info: tarTestInfo{name: "bad", size: 3000}})
			require.NoError(t, err)
			_, err = writeContent(w, bytes.Repeat([]byte("x"), 1000))
			require.NoError(t, err)
			require.ErrorIs(t, w.Finish(nil, sourceErr), transfer.ErrMemberSettled)
			writeTarTestMember(t, s, "after", []byte("after"), nil)
			result, err := s.Finalize(context.Background(), nil)
			require.NoError(t, err)
			require.NoError(t, result.Stop)

			root := t.TempDir()
			copied := filepath.Join(root, "archive-1.tar")
			require.NoError(t, os.WriteFile(copied, tarTestBytes(d), 0600))
			archive, err := decodeTarCopy(t, tool, copied)
			require.NoError(t, err)
			run := func(args ...string) string {
				cmd := exec.Command(gnu, args...)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				require.NoError(t, cmd.Run(), stderr.String())
				require.Empty(t, stderr.String())
				return stdout.String()
			}

			// GNU tar lists each member once, without a warning, and extracts the voided one at its declared size
			// with zeros for what could not be read.
			var members []string
			for _, line := range strings.Split(strings.TrimSpace(run("--list", "--verbose", "--file="+archive)), "\n") {
				fields := strings.Fields(line)
				members = append(members, fields[2]+" "+fields[len(fields)-1])
			}
			require.Equal(t, []string{"6 before", "3000 dir/bad", "5 after"}, members)
			output := filepath.Join(root, "output")
			require.NoError(t, os.Mkdir(output, 0700))
			run("--extract", "--file="+archive, "--directory="+output, "--same-permissions", "--no-same-owner", "--xattrs")
			for name, data := range map[string]string{"before": "before", "dir/bad": strings.Repeat("x", 1000) + strings.Repeat("\x00", 2000), "after": "after"} {
				extracted := filepath.Join(output, filepath.FromSlash(name))
				actual, err := os.ReadFile(extracted)
				require.NoError(t, err)
				require.Equal(t, data, string(actual), name)
				info, err := os.Stat(extracted)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0640), info.Mode().Perm(), name)
				require.True(t, info.ModTime().Equal(tarTestInfo{}.ModTime()), name)
			}
		})
	}
}
