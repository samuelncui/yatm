package parity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
)

// openTestFile opens a data shard's file or stops the test.
func openTestFile(t *testing.T, directory string, shard DataShard, create bool) *DataFile {
	t.Helper()
	f, err := OpenDataFile(directory, shard, create)
	if err != nil {
		t.Fatalf("OpenDataFile failed: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// checkContent checks a shard file's length and every byte, read at once and in unaligned pieces.
func checkContent(t *testing.T, f ShardReader, want []byte) {
	t.Helper()
	if f.Size() != int64(len(want)) {
		t.Fatalf("shard holds %d bytes, want %d", f.Size(), len(want))
	}
	for _, piece := range []int{len(want), blockBytes/2 + 3} {
		got, err := io.ReadAll(&sectionReader{r: f, piece: piece})
		if err != nil {
			t.Fatalf("read in pieces of %d failed: %v", piece, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("content read in pieces of %d differs", piece)
		}
	}
	if n, err := f.ReadAt(make([]byte, 1), f.Size()); n != 0 || err != io.EOF {
		t.Fatalf("read at the end returned %d, %v", n, err)
	}
}

// sectionReader reads a shard from its start in pieces of at most piece bytes.
type sectionReader struct {
	r     ShardReader
	piece int
	off   int64
}

func (s *sectionReader) Read(p []byte) (int, error) {
	if s.off == s.r.Size() {
		return 0, io.EOF
	}
	n, err := s.r.ReadAt(p[:min(len(p), max(s.piece, 1), int(s.r.Size()-s.off))], s.off)
	s.off += int64(n)
	return n, err
}

// positionsAround are the lengths at and next to block boundaries, up to three blocks.
var positionsAround = []int64{
	0, 1, blockBytes - 1, blockBytes, blockBytes + 1, 2*blockBytes - 1, 2 * blockBytes, 2*blockBytes + 1, 3 * blockBytes,
}

func TestShardFileAppendsAndTruncatesAtEveryBoundary(t *testing.T) {
	content := randomBytes(rand.New(rand.NewPCG(20, 0)), 3*blockBytes+10)
	directory := t.TempDir()
	for member, first := range positionsAround {
		for index, second := range positionsAround {
			// Append in two parts across a reopening, so a partial last block continues.
			shard := DataShard{Member: member + 1, Index: index + 1}
			f := openTestFile(t, directory, shard, true)
			if _, err := f.Write(content[:first]); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			f = openTestFile(t, directory, shard, false)
			if _, err := f.Write(content[first:max(first, second)]); err != nil {
				t.Fatal(err)
			}

			// A flush covers exactly what this opening wrote, from the CRC32C it replaced to the end.
			from, to := fileOffset(first), fileBytes(max(first, second))
			if err := f.Flush(func(_ *os.File, offset, size int64) error {
				if offset != from || size != to-from {
					t.Fatalf("appending %d to %d bytes flushed %d+%d, want %d to %d", first, second, offset, size, from, to)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.Flush(func(*os.File, int64, int64) error { return errors.New("nothing to flush") }); err != nil {
				t.Fatal(err)
			}
			checkContent(t, f, content[:max(first, second)])

			// Cut to the shorter length, then append other bytes there.
			cut := min(first, second)
			if err := f.Truncate(cut); err != nil {
				t.Fatalf("truncate from %d to %d failed: %v", max(first, second), cut, err)
			}
			checkContent(t, f, content[:cut])
			if _, err := f.Write(content[:7]); err != nil {
				t.Fatal(err)
			}
			want := append(bytes.Clone(content[:cut]), content[:7]...)
			checkContent(t, f, want)
			f.Close()
			checkContent(t, openTestFile(t, directory, shard, false), want)
			os.Remove(filepath.Join(directory, shard.FileName()))
		}
	}

	// A longer length than the shard's is an error, and a missing file is only created on request.
	shard := DataShard{Member: 1, Index: 1}
	if _, err := OpenDataFile(directory, shard, false); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("opening a missing shard returned %v", err)
	}
	f := openTestFile(t, directory, shard, true)
	if err := f.Truncate(1); err == nil {
		t.Fatal("an empty shard was truncated to 1 byte")
	}
}

func TestShardFileTruncatesWhatACrashLeft(t *testing.T) {
	content := randomBytes(rand.New(rand.NewPCG(21, 0)), 3*blockBytes)
	directory := t.TempDir()
	shard := DataShard{Member: 3, Index: 2}
	path := filepath.Join(directory, shard.FileName())
	for _, recorded := range positionsAround {
		// The recorded part is on the disk; a crash then left any part of an append's bytes, whose
		// overwritten CRC32C and torn end do not match.
		for _, torn := range []int64{0, 1, 3, 4, 5, 700, blockBytes, blockBytes + 3, blockBytes + 4} {
			f := openTestFile(t, directory, shard, true)
			if _, err := f.Write(content[:recorded]); err != nil {
				t.Fatal(err)
			}
			garbage := bytes.Repeat([]byte{0xa5}, int(max(torn, sumBytes)))
			if _, err := f.file.WriteAt(garbage, fileOffset(recorded)); err != nil {
				t.Fatal(err)
			}
			if err := f.file.Truncate(fileBytes(recorded) + torn); err != nil {
				t.Fatal(err)
			}
			f.Close()

			// Cutting the reopened shard to the recorded length restores it.
			f = openTestFile(t, directory, shard, false)
			if err := f.Truncate(recorded); err != nil {
				t.Fatalf("truncate to %d with %d torn bytes failed: %v", recorded, torn, err)
			}
			checkContent(t, f, content[:recorded])
			if info, err := os.Stat(path); err != nil || info.Size() != fileBytes(recorded) {
				t.Fatalf("the file holds %v bytes, want %d", info.Size(), fileBytes(recorded))
			}
			f.Close()
			os.Remove(path)
		}
	}
}

func TestShardFileReportsDamage(t *testing.T) {
	directory, shard := t.TempDir(), DataShard{Member: 7, Index: 4}
	f := openTestFile(t, directory, shard, true)
	content := randomBytes(rand.New(rand.NewPCG(22, 0)), 2*blockBytes+100)
	if _, err := f.Write(content); err != nil {
		t.Fatal(err)
	}

	// A changed byte of a block or of its CRC32C damages the block; the blocks around it stay readable.
	for _, offset := range []int64{blockBytes + sumBytes, 2*(blockBytes+sumBytes) - 1} {
		original := make([]byte, 1)
		if _, err := f.file.ReadAt(original, offset); err != nil {
			t.Fatal(err)
		}
		f.file.WriteAt([]byte{original[0] ^ 1}, offset)
		var damaged *DamagedShardError
		n, err := f.ReadAt(make([]byte, len(content)), 0)
		if n != blockBytes || !errors.As(err, &damaged) || damaged.Shard != "data-7-4" || damaged.Offset != blockBytes {
			t.Fatalf("reading a damaged block returned %d, %v", n, err)
		}
		if _, err := f.ReadAt(make([]byte, 100), 2*blockBytes); err != nil {
			t.Fatalf("reading an intact block failed: %v", err)
		}
		f.file.WriteAt(original, offset)
	}
	checkContent(t, f, content)

	// Continuing a damaged last block keeps the damage detectable.
	f.file.WriteAt([]byte{content[2*blockBytes] ^ 1}, fileOffset(2*blockBytes))
	f.Close()
	f = openTestFile(t, directory, shard, false)
	if _, err := f.Write(content[:50]); err != nil {
		t.Fatal(err)
	}
	var damaged *DamagedShardError
	if _, err := f.ReadAt(make([]byte, 1), 2*blockBytes+120); !errors.As(err, &damaged) || damaged.Offset != 2*blockBytes {
		t.Fatalf("reading behind a damaged byte returned %v", err)
	}

	// A torn last block reads as an error, never as other bytes.
	if err := os.Truncate(filepath.Join(directory, shard.FileName()), fileOffset(2*blockBytes)+60); err != nil {
		t.Fatal(err)
	}
	f = openTestFile(t, directory, shard, false)
	if _, err := f.ReadAt(make([]byte, 1), 2*blockBytes); !errors.As(err, &damaged) {
		t.Fatalf("reading a torn block returned %v", err)
	}
}

func TestParityFile(t *testing.T) {
	directory, shard := t.TempDir(), ParityShard{Group: 5, Index: 2}
	path := filepath.Join(directory, shard.FileName())
	for _, length := range positionsAround {
		// The final name appears only with Commit, replacing leftovers of the same shard.
		if err := os.WriteFile(path+TemporarySuffix, []byte("interrupted"), 0o600); err != nil {
			t.Fatal(err)
		}
		content := randomBytes(rand.New(rand.NewPCG(23, uint64(length))), int(length))
		w, err := CreateParityFile(directory, shard)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the shard has its final name before Commit: %v", err)
		}
		if err := errors.Join(w.Commit(sha256.Sum256([]byte("source"))), w.Discard()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path + TemporarySuffix); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a temporary file stays: %v", err)
		}

		// It reads back with its length and SHA-256.
		f, err := OpenParityFile(directory, shard)
		if err != nil {
			t.Fatal(err)
		}
		checkContent(t, f, content)
		if sum := sha256.Sum256(content); !bytes.Equal(f.SHA256(), sum[:]) {
			t.Fatal("SHA-256 differs")
		}
		if f.Source() != sha256.Sum256([]byte("source")) {
			t.Fatal("the name of the source differs")
		}
		f.Close()

		// Any damage to the footer or a cut file is found when it is opened.
		whole, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		damages := map[string][]byte{"cut": whole[:len(whole)-1], "short": whole[:min(len(whole), 10)], "longer": append(bytes.Clone(whole), 0)}
		for _, at := range []int{0, 8, 39, 40, 71, 72, 75} {
			changed := bytes.Clone(whole)
			changed[len(whole)-footerBytes+at] ^= 1
			damages[fmt.Sprintf("footer byte %d", at)] = changed
		}
		for name, damage := range damages {
			if err := os.WriteFile(path, damage, 0o600); err != nil {
				t.Fatal(err)
			}
			var damaged *DamagedShardError
			if _, err := OpenParityFile(directory, shard); !errors.As(err, &damaged) || damaged.Offset != -1 {
				t.Fatalf("%s: opening returned %v", name, err)
			}
		}
		os.Remove(path)
	}

	// Discard removes an unfinished file.
	w, err := CreateParityFile(directory, shard)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Discard(); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 0 {
		t.Fatalf("%d files stay after Discard", len(entries))
	}
}

func TestCoefficients(t *testing.T) {
	rng := rand.New(rand.NewPCG(24, 0))
	for _, c := range [][2]int{{4, 2}, {1, 1}, {8, 3}, {200, 56}} {
		// Data shards of mixed lengths, one empty.
		k, m := c[0], c[1]
		coder := newTestCoder(t, k, m)
		data := make([][]byte, k)
		sources := make([]ShardReader, k)
		for q := range data {
			data[q] = randomBytes(rng, (q*37)%101)
			sources[q] = bytes.NewReader(data[q])
		}
		data[k-1] = randomBytes(rng, 101)
		sources[k-1] = bytes.NewReader(data[k-1])
		sinks := make([]io.Writer, m)
		for r := range sinks {
			sinks[r] = new(bytes.Buffer)
		}
		if _, err := coder.EncodeGroup(context.Background(), sources, sinks, 16); err != nil {
			t.Fatal(err)
		}

		// Each parity shard is the sum of its data shards times the coefficients, which are never 0.
		for r := 1; r <= m; r++ {
			sum := make([]byte, 101)
			for q := 1; q <= k; q++ {
				coefficient := coder.Coefficient(r, q)
				if coefficient == 0 {
					t.Fatalf("%d+%d: coefficient of parity index %d, data position %d is 0", k, m, r, q)
				}
				for x, v := range data[q-1] {
					sum[x] ^= refMul[coefficient][v]
				}
			}
			if !bytes.Equal(sinks[r-1].(*bytes.Buffer).Bytes(), sum) {
				t.Fatalf("%d+%d: parity index %d is not the recorded sum", k, m, r)
			}
		}
	}
}
