package framedtar

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/stretchr/testify/require"
)

const mib = 1 << 20

// frameFormats are the three Compression choices: off, and each algorithm.
var frameFormats = []struct {
	name      string
	algorithm compression.Algorithm
	enabled   bool
}{{"off", compression.Zstd, false}, {"zstd", compression.Zstd, true}, {"lz4", compression.LZ4, true}}

// testOptions returns small bounded options of one format; Compression off is the zero choice.
func testOptions(algorithm compression.Algorithm, enabled bool, frameBytes int) Options {
	options := Options{Stream: compression.StreamOptions{Workers: 3, FrameBytes: frameBytes}}
	if enabled {
		options.Rule = compression.NewRule(algorithm, true, compression.BuiltinExclusions(), nil)
		options.Stream.Algorithm = algorithm
	}
	return options
}

// testInfo is a regular file's facts.
type testInfo struct {
	size  int64
	mode  fs.FileMode
	mtime time.Time
}

func (i testInfo) Name() string       { return "" }
func (i testInfo) Size() int64        { return i.size }
func (i testInfo) Mode() fs.FileMode  { return i.mode }
func (i testInfo) ModTime() time.Time { return i.mtime }
func (i testInfo) IsDir() bool        { return i.mode.IsDir() }
func (i testInfo) Sys() any           { return nil }

var testTime = time.Unix(1700000000, 123456789)

// testFile is one file to write. A void file's source fails after readable bytes of its data.
type testFile struct {
	name     string
	data     []byte
	void     bool
	readable int
	mode     fs.FileMode
	xattrs   map[string][]byte
}

func (f testFile) header() Header {
	mode := f.mode
	if mode == 0 {
		mode = 0o640
	}
	return Header{Name: f.name, Info: testInfo{size: int64(len(f.data)), mode: mode, mtime: testTime}, Xattrs: f.xattrs}
}

// content returns what the member holds: zeros stand for what a voided file's source did not give.
func (f testFile) content() []byte {
	if !f.void {
		return f.data
	}
	return append(slices.Clone(f.data[:f.readable]), make([]byte, len(f.data)-f.readable)...)
}

// writeContent writes content that stays unchanged.
func writeContent(m *Member, content []byte) error { return m.WriteOwned(content, func() {}) }

// writeFile writes one member in uneven pieces.
func writeFile(t testing.TB, w *Writer, file testFile, written func(Extent)) *Member {
	t.Helper()
	m, err := w.Open(file.header(), written)
	require.NoError(t, err, file.name)
	data := file.data
	if file.void {
		data = data[:file.readable]
	}
	for step := 1; len(data) > 0; step = step*7 + 3 {
		// Write copies the piece, so its buffer is free at once.
		piece := slices.Clone(data[:min(len(data), step)])
		_, err := m.Write(piece)
		require.NoError(t, err, file.name)
		clear(piece)
		data = data[len(piece):]
	}
	if file.void {
		require.NoError(t, m.Void(), file.name)
		return m
	}
	sum := sha256.Sum256(file.data)
	require.NoError(t, m.Finish(sum[:]), file.name)
	return m
}

// writeObject writes a whole object and returns its bytes and its members' extents.
func writeObject(t testing.TB, options Options, files []testFile) ([]byte, []Extent) {
	t.Helper()
	var object bytes.Buffer
	w := NewWriter(&object, options)
	members := make([]*Member, len(files))
	for i, file := range files {
		members[i] = writeFile(t, w, file, nil)
	}
	require.NoError(t, w.Close())
	extents := make([]Extent, len(files))
	for i, m := range members {
		var ok bool
		extents[i], ok = m.Extent()
		require.True(t, ok)
	}
	return object.Bytes(), extents
}

// testFrame is one frame of an object with its plaintext and how it stores it.
type testFrame struct {
	compression.FrameInfo
	raw   bool // every block is stored as is; test content is compressible, so only Raw frames are
	plain []byte
}

func (f testFrame) end() uint64 { return f.Offset + f.Size }

// readFrames returns the frames of an object.
func readFrames(t testing.TB, object []byte) []testFrame {
	t.Helper()
	r := compression.NewFrameReader(bytes.NewReader(object))
	var frames []testFrame
	for {
		if _, err := r.Next(); err == io.EOF {
			return frames
		} else {
			require.NoError(t, err)
		}
		var plain bytes.Buffer
		info, err := r.Decode(&plain)
		require.NoError(t, err)
		data := object[info.Offset : info.Offset+info.Size]
		frames = append(frames, testFrame{FrameInfo: info, raw: !info.Skippable && rawBlocks(data), plain: plain.Bytes()})
	}
}

// rawBlocks reports whether the first block of a frame is stored as is.
func rawBlocks(frame []byte) bool {
	if compression.FrameAlgorithm(frame) == compression.LZ4 {
		return binary.LittleEndian.Uint32(frame[15:])>>31 == 1
	}
	return frame[zstdHeaderBytes(frame)]>>1&3 == 0
}

// zstdHeaderBytes returns the length of a single-segment Zstandard frame header.
func zstdHeaderBytes(frame []byte) int { return 5 + []int{1, 2, 4, 8}[frame[4]>>6] }

// framesOf returns the frames inside an extent and requires them to fill it.
func framesOf(t testing.TB, frames []testFrame, extent Extent) []testFrame {
	t.Helper()
	first := slices.IndexFunc(frames, func(f testFrame) bool { return f.Offset == extent.Start })
	last := slices.IndexFunc(frames, func(f testFrame) bool { return f.end() == extent.End })
	require.GreaterOrEqual(t, first, 0)
	require.GreaterOrEqual(t, last, first)
	return frames[first : last+1]
}

// readMember reads one member through its extent alone.
func readMember(object []byte, extent Extent) (Header, []byte, Trailer, error) {
	source := bytes.NewReader(object[extent.Start:])
	r, err := OpenMember(source, int64(extent.End-extent.Start))
	if err != nil {
		return Header{}, nil, Trailer{}, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return r.Header(), data, Trailer{}, err
	}
	if read := uint64(len(object)) - uint64(source.Len()); read != extent.End {
		return r.Header(), data, Trailer{}, errors.New("the reader left its extent")
	}
	trailer, err := r.Trailer()
	return r.Header(), data, trailer, err
}

// requireMember requires what was read of a member to be what was written.
func requireMember(t testing.TB, file testFile, header Header, trailer Trailer) {
	t.Helper()
	want := file.header()
	require.Equal(t, want.Name, header.Name)
	require.Equal(t, want.Info.Size(), header.Info.Size(), file.name)
	require.Equal(t, want.Info.Mode(), header.Info.Mode(), file.name)
	require.True(t, want.Info.ModTime().Equal(header.Info.ModTime()), file.name)
	require.True(t, maps.EqualFunc(want.Xattrs, header.Xattrs, bytes.Equal), file.name)
	require.Equal(t, file.void, trailer.Void, file.name)
	require.Equal(t, want.Info.Size(), trailer.Signature.Size, file.name)
	require.Equal(t, testTime.UnixNano(), trailer.Signature.MtimeNS, file.name)
	if file.void {
		require.Empty(t, trailer.Signature.SHA256, file.name)
		return
	}
	sum := sha256.Sum256(file.data)
	require.Equal(t, sum[:], trailer.Signature.SHA256, file.name)
}

// requireObject requires every member to read back through its extent.
func requireObject(t testing.TB, object []byte, extents []Extent, files []testFile) {
	t.Helper()
	for i, file := range files {
		header, data, trailer, err := readMember(object, extents[i])
		require.NoError(t, err, file.name)
		requireMember(t, file, header, trailer)
		require.True(t, bytes.Equal(file.content(), data), file.name)
	}
}

// walk returns the members a walk finds.
func walk(object []byte) (members []*WalkedMember, complete bool, err error) {
	complete, err = Walk(bytes.NewReader(object), nil, func(m *WalkedMember) error {
		members = append(members, m)
		return nil
	})
	return members, complete, err
}

// decode returns the plain tar an object holds.
func decode(t testing.TB, object []byte) []byte {
	t.Helper()
	plain, err := io.ReadAll(compression.NewStreamReader(bytes.NewReader(object)))
	require.NoError(t, err)
	return plain
}

// tarEntries returns every entry the standard reader finds in an object, with its content.
func tarEntries(t testing.TB, object []byte) (headers []*tar.Header, contents [][]byte) {
	t.Helper()
	r := tar.NewReader(bytes.NewReader(decode(t, object)))
	for {
		header, err := r.Next()
		if err == io.EOF {
			return headers, contents
		}
		require.NoError(t, err)
		data, err := io.ReadAll(r)
		require.NoError(t, err)
		headers, contents = append(headers, header), append(contents, data)
	}
}

// text returns deterministic compressible content.
func text(n int, seed uint64) []byte {
	words := []string{"tape", "archive", "volume", "frame", "block", "library", "restore", "scan", "of", "media"}
	rng := rand.New(rand.NewPCG(seed, 0))
	data := make([]byte, 0, n+16)
	for len(data) < n {
		data = append(append(data, words[rng.IntN(len(words))]...), ' ')
	}
	return data[:n]
}

// noise returns deterministic incompressible content.
func noise(n int, seed uint64) []byte {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	data := make([]byte, n)
	_, _ = rand.NewChaCha8(key).Read(data)
	return data
}

// signatureOf returns the entry of a file with an unknown hash.
func signatureOf(file testFile) signature.Entry {
	return signature.Entry{Size: int64(len(file.data)), MtimeNS: testTime.UnixNano()}
}
