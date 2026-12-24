package framedtar

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

// smallHeaderBytes is the header chain of a file with a short name and no xattrs: an extended header with
// one payload block, and the file's own block.
const smallHeaderBytes = 3 * blockBytes

// frameRuleFiles covers every way a member's frames can lie: one frame, several, a boundary inside the
// content and the trailer, a voided Raw member that switches and a voided compressed one that does not.
func frameRuleFiles() []testFile {
	return []testFile{
		{name: "empty"},
		{name: "small.txt", data: text(100, 1)},
		{name: "text.log", data: text(5000, 2), xattrs: map[string][]byte{"user.empty": {}, "user.binary": {0, '\n', '=', 255}}},
		{name: "large.log", data: text(2*mib+mib/2, 3)},
		{name: "photo.jpg", data: text(2*mib+mib/2, 4), mode: 0o755 | fs.ModeSetuid},
		{name: "void.jpg", data: text(3*mib, 5), void: true, readable: mib + mib/2 + 77},
		{name: "void.log", data: text(3*mib, 6), void: true, readable: mib + mib/2 + 77},
		{name: "exact.log", data: text(2*mib-smallHeaderBytes-trailerBytes, 7)}, // fills two frames
		{name: "split.jpg", data: text(mib-smallHeaderBytes-512, 8)},            // a frame ends inside the trailer
		{name: "apart.jpg", data: text(mib-smallHeaderBytes, 9)},                // the trailer has its own frame
		{name: "after.txt", data: text(10, 10)},
	}
}

func TestFrameRule(t *testing.T) {
	for _, format := range frameFormats {
		t.Run(format.name, func(t *testing.T) {
			files := frameRuleFiles()
			options := testOptions(format.algorithm, format.enabled, mib)
			object, extents := writeObject(t, options, files)
			frames := readFrames(t, object)
			require.Zero(t, extents[0].Start)
			for i, file := range files {
				// Members follow each other with nothing between their frames, so no frame spans two files.
				if i > 0 {
					require.Equal(t, extents[i-1].End, extents[i].Start, file.name)
				}
				run := framesOf(t, frames, extents[i])
				var plain []byte
				for _, frame := range run {
					require.Equal(t, format.algorithm, frame.Algorithm)
					require.False(t, frame.Skippable)
					plain = append(plain, frame.plain...)
				}

				// The run holds the header chain, the content and the trailer, and nothing else.
				encoded, err := encodeHeader(file.header())
				require.NoError(t, err)
				if len(file.xattrs) == 0 {
					require.Len(t, encoded, smallHeaderBytes)
				}
				require.True(t, bytes.HasPrefix(plain, encoded), file.name)
				content := plain[len(encoded):]
				require.True(t, bytes.HasPrefix(content, file.content()), file.name)
				require.Equal(t, paddedBytes(int64(len(file.data)))+trailerBytes, uint64(len(content)), file.name)

				// A new frame starts after each full frame size, and a voided Raw member turns compressed with one.
				raw := !options.Rule.Content(file.name, int64(len(file.data)))
				var want []string
				split := func(size int, raw bool) {
					for ; size > 0; size -= mib {
						want = append(want, fmt.Sprintf("%d raw=%t", min(size, mib), raw))
					}
				}
				if file.void && raw {
					stored := min((len(encoded)+file.readable+mib-1)/mib*mib, len(plain))
					split(stored, true)
					split(len(plain)-stored, false)
				} else {
					split(len(plain), raw)
				}
				var got []string
				for _, frame := range run {
					got = append(got, fmt.Sprintf("%d raw=%t", frame.ContentSize, frame.raw))
				}
				require.Equal(t, want, got, file.name)
			}

			// Tar's two zero blocks end the object in a frame of their own.
			last := frames[len(frames)-1]
			require.Equal(t, extents[len(extents)-1].End, last.Offset)
			require.Equal(t, make([]byte, 1024), last.plain)
			require.LessOrEqual(t, last.Size, options.EndBound())

			// Every member and the whole object read back.
			requireObject(t, object, extents, files)
			members, complete, err := walk(object)
			require.NoError(t, err)
			require.True(t, complete)
			require.Len(t, members, len(files))
			for i, file := range files {
				requireMember(t, file, members[i].Header, members[i].Trailer)
				require.Equal(t, extents[i], members[i].Extent)
				require.Nil(t, members[i].Damage)
			}
		})
	}
}

func TestMemberCompression(t *testing.T) {
	// The Writer and the walk name the same algorithm: that of a member its frames shrank, and none for one
	// stored Raw or one that only took more bytes.
	random := make([]byte, 64*mib)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(random)
	files := []testFile{{name: "text.log", data: text(5000, 1)}, {name: "random.bin", data: random}, {name: "photo.jpg", data: text(5000, 2)}, {name: "small.txt"}}
	for _, format := range frameFormats {
		t.Run(format.name, func(t *testing.T) {
			var object bytes.Buffer
			w := NewWriter(&object, testOptions(format.algorithm, format.enabled, mib))
			var written []*Member
			for _, file := range files {
				written = append(written, writeFile(t, w, file, nil))
			}
			require.NoError(t, w.Close())
			members, _, err := walk(object.Bytes())
			require.NoError(t, err)
			require.Len(t, members, len(files))
			for i, file := range files {
				_, ok := written[i].Extent()
				require.True(t, ok)
				want := compression.Algorithm("")
				if format.enabled && file.name == "text.log" {
					want = format.algorithm
				}
				require.Equal(t, want, written[i].Compression(), file.name)
				require.Equal(t, want, members[i].Compression, file.name)
			}
		})
	}
}

func TestTrailer(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	files := []testFile{{name: "a", data: []byte("content")}, {name: "b", data: []byte("content"), void: true, readable: 3}}
	object, _ := writeObject(t, Options{}, files)

	// The standard reader finds one global header after each file, whose only record is the comment.
	headers, _ := tarEntries(t, object)
	require.Len(t, headers, 4)
	sum := sha256.Sum256(files[0].data)
	for i, want := range []string{
		fmt.Sprintf("yatm.signature size=7 mtime_ns=1700000000123456789 sha256=%x", sum),
		"yatm.signature size=7 mtime_ns=1700000000123456789 void=1",
	} {
		require.Equal(t, files[i].name, headers[2*i].Name)
		require.Equal(t, byte(tar.TypeXGlobalHeader), headers[2*i+1].Typeflag)
		require.Equal(t, map[string]string{"comment": want}, headers[2*i+1].PAXRecords)
	}

	// The longest trailer keeps the fixed size the walk relies on.
	longest := Trailer{Void: true}
	longest.Signature.Size, longest.Signature.MtimeNS, longest.Signature.SHA256 = math.MaxInt64, math.MinInt64, sum[:]
	encoded, err := encodeTrailer(longest)
	require.NoError(t, err)
	require.Len(t, encoded, trailerBytes)

	// Every trailer is what the standard writer emits, whatever number of digits its record's length has.
	lengths := make(map[int]bool)
	for digits := range 18 {
		for _, hash := range [][]byte{nil, sum[:]} {
			for _, void := range []bool{false, true} {
				trailer := Trailer{Void: void}
				trailer.Signature.Size, trailer.Signature.MtimeNS = int64(math.Pow10(digits)), -int64(math.Pow10(18-digits/2))
				trailer.Signature.SHA256 = hash
				text, err := formatTrailer(trailer)
				require.NoError(t, err)
				want, err := encodeChain(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX,
					PAXRecords: map[string]string{commentRecord: text}})
				require.NoError(t, err)
				got, err := encodeTrailer(trailer)
				require.NoError(t, err)
				require.Equal(t, want, got, text)
				lengths[len(strconv.Itoa(bytes.IndexByte(got[blockBytes:], 0)))] = true
			}
		}
	}
	require.Equal(t, map[int]bool{2: true, 3: true}, lengths)

	// The void flag is this container's token: it has one spelling, and other programs' comments are not
	// trailers.
	signed := "yatm.signature size=1 mtime_ns=2 sha256=" + hash
	for _, tc := range []struct {
		comment     string
		void, found bool
		fails       bool
	}{
		{comment: signed, found: true},
		{comment: signed + " void=1", found: true, void: true},
		{comment: signed + " later=2 void=1 more", found: true, void: true},
		{comment: signed + " void=0", found: true, fails: true},
		{comment: signed + " void", found: true, fails: true},
		{comment: signed + " void=1 void=1", found: true, fails: true},
		{comment: "yatm.signature size=1", found: true, fails: true},
		{comment: "570cca48deadbeef"},
		{comment: "void=1"},
		{comment: ""},
	} {
		trailer, found, err := parseTrailer(tc.comment)
		require.Equal(t, tc.fails, err != nil, tc.comment)
		require.Equal(t, tc.found, found, tc.comment)
		require.Equal(t, tc.void, trailer.Void, tc.comment)
	}
}

func TestVoid(t *testing.T) {
	for _, format := range frameFormats {
		for _, name := range []string{"bad.jpg", "bad.log"} { // Raw, and compressed where the format compresses
			for _, readable := range []int{0, 1000, mib + mib/2, 3 * mib, 3*mib + 100} {
				t.Run(fmt.Sprintf("%s/%s/%d", format.name, name, readable), func(t *testing.T) {
					files := []testFile{
						{name: "before", data: text(5000, 1)},
						{name: name, data: text(3*mib+100, 2), void: true, readable: readable},
						{name: "after", data: text(5000, 3)},
					}
					options := testOptions(format.algorithm, format.enabled, mib)
					object, extents := writeObject(t, options, files)

					// The standard reader sees three files of their declared sizes, each with its trailer and no
					// further member; the voided one ends in zeros.
					headers, contents := tarEntries(t, object)
					require.Len(t, headers, 6)
					for i, file := range files {
						require.Equal(t, file.name, headers[2*i].Name)
						require.Equal(t, int64(len(file.data)), headers[2*i].Size)
						require.True(t, bytes.Equal(file.content(), contents[2*i]), file.name)
						require.Equal(t, byte(tar.TypeXGlobalHeader), headers[2*i+1].Typeflag)
					}

					// What the source did not give, with the trailer, lies only in compressed frames.
					encoded, err := encodeHeader(files[1].header())
					require.NoError(t, err)
					start := uint64(0)
					for _, frame := range framesOf(t, readFrames(t, object), extents[1]) {
						if start >= uint64(len(encoded)+readable) {
							require.False(t, frame.raw)
						}
						start += frame.ContentSize
					}
					requireObject(t, object, extents, files)
				})
			}
		}
	}
}

// TestWriteCopiesAtFrameBoundaries reuses the buffer of a write that starts a Raw frame.
func TestWriteCopiesAtFrameBoundaries(t *testing.T) {
	file := testFile{name: "raw.bin", data: noise(3*mib, 1)}
	var object bytes.Buffer
	w := NewWriter(&object, testOptions(compression.Zstd, false, mib))
	m, err := w.Open(file.header(), nil)
	require.NoError(t, err)
	encoded, err := encodeHeader(file.header())
	require.NoError(t, err)

	// The first write ends with the first frame, and the next ones share one buffer.
	first := mib - len(encoded)
	_, err = m.Write(file.data[:first])
	require.NoError(t, err)
	buffer := make([]byte, 64<<10)
	for data := file.data[first:]; len(data) > 0; {
		n := copy(buffer, data)
		_, err := m.Write(buffer[:n])
		require.NoError(t, err)
		clear(buffer)
		data = data[n:]
	}
	sum := sha256.Sum256(file.data)
	require.NoError(t, m.Finish(sum[:]))
	require.NoError(t, w.Close())
	extent, ok := m.Extent()
	require.True(t, ok)
	requireObject(t, object.Bytes(), []Extent{extent}, []testFile{file})
}

func TestVoidCost(t *testing.T) {
	const size = 1 << 30
	for _, tc := range []struct {
		algorithm compression.Algorithm
		most      uint64
	}{{compression.Zstd, 256 << 10}, {compression.LZ4, 6 << 20}} {
		t.Run(string(tc.algorithm), func(t *testing.T) {
			// The source of a Raw 1 GiB file fails before its first byte, so all but the first frame shrinks.
			var object bytes.Buffer
			w := NewWriter(&object, testOptions(tc.algorithm, true, 0))
			m, err := w.Open(Header{Name: "disk.mkv", Info: testInfo{size: size, mode: 0o600, mtime: testTime}}, nil)
			require.NoError(t, err)
			require.NoError(t, m.Void())
			require.NoError(t, w.Close())
			extent, ok := m.Extent()
			require.True(t, ok)
			t.Logf("1 GiB of zeros takes %d bytes", extent.End-extent.Start)
			require.Less(t, extent.End-extent.Start, compression.ChunkBytes+tc.most)

			// The standard reader still finds a file of the declared size.
			r := tar.NewReader(compression.NewStreamReader(&object))
			header, err := r.Next()
			require.NoError(t, err)
			require.Equal(t, int64(size), header.Size)
			var content zeroCounter
			_, err = io.Copy(&content, r)
			require.NoError(t, err)
			require.Equal(t, zeroCounter{zeros: size}, content)
		})
	}
}

// zeroCounter counts the zeros and the other bytes written to it.
type zeroCounter struct{ zeros, others int64 }

func (c *zeroCounter) Write(p []byte) (int, error) {
	zeros := int64(bytes.Count(p, []byte{0}))
	c.zeros += zeros
	c.others += int64(len(p)) - zeros
	return len(p), nil
}

// TestBound writes incompressible members, finished and voided around frame boundaries, whose frames must
// stay within the bound reserved for them.
func TestBound(t *testing.T) {
	data := noise(3*mib+100, 1)
	for _, format := range frameFormats {
		for _, size := range []int{0, 1, 511, 4096, mib - 2560, mib - 1024, mib, 3*mib + 100} {
			for _, name := range []string{"raw.jpg", "file.bin"} {
				for _, readable := range []int{-1, 0, size / 2, max(size-1, 0), size} {
					options := testOptions(format.algorithm, format.enabled, mib)
					options.Stream.Level = compression.LevelFastest
					file := testFile{name: name, data: data[:size], void: readable >= 0, readable: max(readable, 0)}
					bound, err := options.Bound(file.header())
					require.NoError(t, err)

					// A voided member whose padding does not shrink is the worst case, so its zeros are noise here.
					var object bytes.Buffer
					w := NewWriter(&object, options)
					m, err := w.Open(file.header(), nil)
					require.NoError(t, err)
					require.NoError(t, writeContent(m, file.data[:file.readable]))
					rest := file.data[file.readable:]
					if raw := min(uint64(len(rest)), w.codec.RawFrameLeft()); file.void && raw < uint64(len(rest)) {
						require.NoError(t, writeContent(m, rest[:raw]))
						require.NoError(t, w.codec.Raw(0))
						rest = rest[raw:]
					}
					require.NoError(t, writeContent(m, rest))
					require.NoError(t, m.Finish(make([]byte, 32)))
					require.NoError(t, w.Close())
					extent, ok := m.Extent()
					require.True(t, ok)
					require.LessOrEqual(t, extent.End-extent.Start, bound, "%s size=%d readable=%d", format.name, size, readable)
					require.Less(t, bound-uint64(size), uint64(8192), "the bound stays close to an incompressible member")
				}
			}
		}
	}
}

func TestHeaderRefusal(t *testing.T) {
	regular := testInfo{size: 3, mode: 0o600, mtime: testTime}
	refused := map[string]Header{
		"no info":        {Name: "a"},
		"directory":      {Name: "a", Info: testInfo{mode: fs.ModeDir | 0o755}},
		"negative size":  {Name: "a", Info: testInfo{size: -1}},
		"oversized":      {Name: "a", Info: testInfo{size: math.MaxInt64}},
		"empty path":     {Info: regular},
		"parent path":    {Name: "../a", Info: regular},
		"absolute path":  {Name: "/a", Info: regular},
		"zero in path":   {Name: "a\x00b", Info: regular},
		"not UTF-8":      {Name: "a\xff", Info: regular},
		"long path":      {Name: strings.Repeat("long/", 1000) + "a", Info: regular},
		"empty xattr":    {Name: "a", Info: regular, Xattrs: map[string][]byte{"": nil}},
		"xattr with =":   {Name: "a", Info: regular, Xattrs: map[string][]byte{"user.a=b": nil}},
		"large metadata": {Name: "a", Info: regular, Xattrs: map[string][]byte{"user.a": make([]byte, 600<<10), "user.b": make([]byte, 600<<10)}},
	}

	// A refusal emits nothing, and the object takes the members after it.
	var object bytes.Buffer
	w := NewWriter(&object, Options{})
	for name, header := range refused {
		_, err := w.Open(header, nil)
		require.ErrorIs(t, err, ErrHeader, name)
		_, err = Options{}.Bound(header)
		require.ErrorIs(t, err, ErrHeader, name)
	}
	file := testFile{name: strings.Repeat("目录/", 60) + "файл", data: []byte("kept"),
		xattrs: map[string][]byte{"user.large": noise(900<<10, 1)}}
	m := writeFile(t, w, file, nil)
	require.NoError(t, w.Close())
	extent, ok := m.Extent()
	require.True(t, ok)
	require.Zero(t, extent.Start)
	requireObject(t, object.Bytes(), []Extent{extent}, []testFile{file})
}

func TestMemberMisuse(t *testing.T) {
	var object bytes.Buffer
	w := NewWriter(&object, Options{})
	file := testFile{name: "a", data: []byte("content")}
	m, err := w.Open(file.header(), nil)
	require.NoError(t, err)

	// Excess, missing and wrongly described content is refused and leaves the member open to be voided.
	err = writeContent(m, []byte("content and more"))
	require.ErrorIs(t, err, tar.ErrWriteTooLong)
	err = writeContent(m, []byte("cont"))
	require.NoError(t, err)
	require.ErrorIs(t, m.Finish(nil), io.ErrUnexpectedEOF)
	err = writeContent(m, []byte("ent"))
	require.NoError(t, err)
	require.Error(t, m.Finish([]byte("short hash")))
	_, err = w.Open(file.header(), nil)
	require.Error(t, err)
	require.NoError(t, m.Void())
	for _, err := range []error{m.Void(), m.Finish(nil)} {
		require.ErrorIs(t, err, errEnded)
	}
	err = writeContent(m, nil)
	require.ErrorIs(t, err, errEnded)

	// An unknown hash is absent.
	b := testFile{name: "b"}
	m, err = w.Open(b.header(), nil)
	require.NoError(t, err)
	require.NoError(t, m.Finish(nil))
	require.NoError(t, w.Close())
	require.Error(t, w.Close())
	members, complete, err := walk(object.Bytes())
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, members, 2)
	require.True(t, members[0].Trailer.Void)
	require.Empty(t, members[1].Trailer.Signature.SHA256)
	require.False(t, members[1].Trailer.Void)

	// An object cannot end inside a member, and unusable options are refused.
	w = NewWriter(io.Discard, Options{})
	m, err = w.Open(file.header(), nil)
	require.NoError(t, err)
	require.Error(t, w.Close())
	_, ok := m.Extent()
	require.False(t, ok)
	for _, stream := range []compression.StreamOptions{{Algorithm: "gzip"}, {FrameBytes: 129 << 20}, {FrameBytes: 1000}} {
		require.Error(t, Options{Stream: stream}.Check())
	}
}

// limitedWriter fails once it has taken limit bytes.
type limitedWriter struct {
	bytes.Buffer
	limit int
}

var errFull = errors.New("destination is full")

func (w *limitedWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.limit-w.Len())
	_, _ = w.Buffer.Write(p[:n])
	if n < len(p) {
		return n, errFull
	}
	return n, nil
}

func TestDestinationFailure(t *testing.T) {
	// Every member whose last frame reached the destination has an extent, in the callback too, and no
	// member after it does.
	dst := &limitedWriter{limit: 3*mib + mib/2}
	w := NewWriter(dst, testOptions(compression.Zstd, false, mib))
	var reported []Extent // appended on the output goroutine, read after Close
	var members []*Member
	var err error
	for i := 0; err == nil && i < 100; i++ {
		file := testFile{name: fmt.Sprintf("file-%d", i), data: noise(mib, uint64(i))}
		var m *Member
		m, err = w.Open(file.header(), func(extent Extent) { reported = append(reported, extent) })
		if err != nil {
			break
		}
		members = append(members, m)
		if err = writeContent(m, file.data); err == nil {
			err = m.Finish(nil)
		}
	}
	require.ErrorIs(t, err, errFull)
	require.Error(t, w.Close())
	require.Len(t, reported, 3)
	for i, m := range members {
		extent, ok := m.Extent()
		require.Equal(t, i < 3, ok)
		if ok {
			require.Equal(t, reported[i], extent)
		}
	}

	// The cut object still holds them.
	found, complete, err := walk(dst.Bytes())
	require.NoError(t, err)
	require.False(t, complete)
	require.Len(t, found, 3)
}

func TestExtentWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Extent is not final while the destination still holds the member's frame back.
		reader, writer := io.Pipe()
		w := NewWriter(writer, Options{})
		m := writeFile(t, w, testFile{name: "a", data: []byte("content")}, nil)
		got := make(chan Extent, 1)
		go func() {
			extent, _ := m.Extent()
			got <- extent
		}()
		synctest.Wait()
		require.Empty(t, got)

		go func() { _, _ = io.Copy(io.Discard, reader) }()
		require.NotZero(t, (<-got).End)
		w.Abort()
		require.NoError(t, writer.Close())
	})
}
