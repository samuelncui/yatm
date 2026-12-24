package framedtar

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

// recordSink copies what it receives into one record buffer, as a Tape's record packing does.
type recordSink struct {
	record [512 << 10]byte
	at     int
	total  int64
}

func (s *recordSink) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		c := copy(s.record[s.at:], p)
		s.at = (s.at + c) % len(s.record)
		p = p[c:]
	}
	s.total += int64(n)
	return n, nil
}

// BenchmarkWrite writes 256 MiB as files of one size: copied as they are, and as an object. Raw files hold
// noise.
func BenchmarkWrite(b *testing.B) {
	const total, chunk = 256 << 20, 1 << 20
	for _, tc := range []struct {
		name string
		size int
		raw  bool
	}{{"raw", 256 << 20, true}, {"raw", 64 << 10, true}, {"text", 256 << 20, false}, {"text", 64 << 10, false}} {
		data := text(min(tc.size, 16*mib), 1)
		if tc.raw {
			data = noise(len(data), 1)
		}
		info := testInfo{size: int64(tc.size), mode: 0o600, mtime: testTime}
		content := func(write func([]byte) error) {
			for left := tc.size; left > 0; {
				for piece := data; len(piece) > 0 && left > 0; {
					n := min(len(piece), chunk, left)
					if err := write(piece[:n]); err != nil {
						b.Fatal(err)
					}
					piece, left = piece[n:], left-n
				}
			}
		}
		run := func(name string, write func(sink *recordSink)) {
			b.Run(fmt.Sprintf("%s-%dKiB/%s", tc.name, tc.size>>10, name), func(b *testing.B) {
				b.SetBytes(total)
				b.ReportAllocs()
				sink := &recordSink{}
				for b.Loop() {
					write(sink)
				}
				b.ReportMetric(float64(sink.total)/float64(b.N)/total, "ratio")
			})
		}

		if tc.raw {
			run("copy", func(sink *recordSink) {
				for range total / tc.size {
					content(func(p []byte) error { _, err := sink.Write(p); return err })
				}
			})
		}
		for _, algorithm := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
			stream := compression.StreamOptions{Algorithm: algorithm}
			options := Options{Stream: stream}
			if !tc.raw {
				options.Rule = compression.NewRule(algorithm, true, nil, nil)
			}
			run("framed-"+string(algorithm), func(sink *recordSink) {
				w := NewWriter(sink, options)
				for range total / tc.size {
					m, err := w.Open(Header{Name: "file", Info: info}, nil)
					require.NoError(b, err)
					content(func(p []byte) error { return writeContent(m, p) })
					require.NoError(b, m.Finish(nil))
				}
				require.NoError(b, w.Close())
			})
		}
	}
}

// BenchmarkRead reads one 64 MiB member and walks an object of 64 KiB members.
func BenchmarkRead(b *testing.B) {
	for _, format := range frameFormats {
		options := testOptions(format.algorithm, format.enabled, 0)
		large, _ := writeObject(b, options, []testFile{{name: "file", data: text(64*mib, 1)}})
		files := make([]testFile, 1024)
		for i := range files {
			files[i] = testFile{name: fmt.Sprintf("file-%d", i), data: text(64<<10, uint64(i))}
		}
		small, extents := writeObject(b, options, files)
		b.Run(format.name+"/member-64MiB", func(b *testing.B) {
			b.SetBytes(64 * mib)
			for b.Loop() {
				members, _, err := walk(large)
				require.NoError(b, err)
				r, err := OpenMember(bytes.NewReader(large), int64(members[0].Extent.End))
				require.NoError(b, err)
				_, err = io.CopyBuffer(io.Discard, struct{ io.Reader }{r}, make([]byte, mib))
				require.NoError(b, err)
			}
		})
		b.Run(format.name+"/members-64KiB", func(b *testing.B) {
			b.SetBytes(64 * mib)
			b.ReportAllocs()
			for b.Loop() {
				for _, extent := range extents {
					_, _, _, err := readMember(small, extent)
					require.NoError(b, err)
				}
			}
		})
		b.Run(format.name+"/walk-64KiB", func(b *testing.B) {
			b.SetBytes(64 * mib)
			b.ReportAllocs()
			for b.Loop() {
				_, complete, err := walk(small)
				require.NoError(b, err)
				require.True(b, complete)
			}
		})
	}
}
