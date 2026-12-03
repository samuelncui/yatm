package compression

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestCLIRecovery checks the recovery route: the public tool of each format decodes writer output,
// including full-chunk and smaller frames, skippable and padding frames between them and hand-built
// Raw frames.
func TestCLIRecovery(t *testing.T) {
	text := pseudoText(ChunkBytes+3<<20, 10)
	random := randomBytes(ChunkBytes+1000, 11)
	for _, tc := range []struct {
		algorithm Algorithm
		tool      string
		rawFrame  func(dst, src []byte) []byte
		block     int // the Raw frame block size
		verify    bool
	}{
		{Zstd, "zstd", appendRawFrame, maxBlockBytes, false},
		{LZ4, "lz4", appendLZ4RawFrame, lz4BlockBytes, true},
	} {
		t.Run(string(tc.algorithm), func(t *testing.T) {
			tool, err := exec.LookPath(tc.tool)
			if err != nil {
				t.Skipf("%s unavailable; install its CLI to run public-tool interoperability", tc.tool)
			}
			parts := []part{
				{data: text[:1]},
				{data: random, raw: true},
				{data: text},
				{data: random[:300], raw: true},
				{data: text[:70000], raw: true},
			}
			stream, _ := writeParts(t, testOptions(tc.algorithm), parts)
			var plain []byte
			for _, p := range parts {
				plain = append(plain, p.data...)
			}
			stream = appendSkippable(stream, 0x184D2A55, []byte("note"))
			stream = AppendPadding(stream, MinPaddingBytes)
			for _, size := range []int{1, tc.block, tc.block + 1, 3 * tc.block} {
				stream = tc.rawFrame(stream, random[:size])
				plain = append(plain, random[:size]...)
			}
			if got := runCLI(t, tool, stream, "-d", "-c", "-q"); !bytes.Equal(got, plain) {
				t.Fatalf("%s decoded %d bytes, want %d", tc.tool, len(got), len(plain))
			}

			// The LZ4 integrity test also accepts the writer's frames and checksums.
			if tc.verify {
				runCLI(t, tool, stream, "-t", "-q")
			}
		})
	}
}

// runCLI runs a compression CLI with stdin and returns its standard output.
func runCLI(t *testing.T, tool string, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(tool, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %q failed: %v: %s", filepath.Base(tool), args, err, stderr.Bytes())
	}
	return out
}
