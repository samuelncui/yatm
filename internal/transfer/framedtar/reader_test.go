package framedtar

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/stretchr/testify/require"
)

func TestDamagedFrames(t *testing.T) {
	for _, format := range frameFormats {
		for _, name := range []string{"bad.jpg", "bad.log"} { // Raw, and compressed where the format compresses
			t.Run(format.name+"/"+name, func(t *testing.T) {
				// The damaged file has a frame with its header, one of content alone and one with its trailer.
				options := testOptions(format.algorithm, format.enabled, mib)
				files := []testFile{
					{name: "before", data: text(5000, 1)},
					{name: name, data: text(2*mib+mib/2, 2)},
					{name: "after", data: text(5000, 3)},
				}
				object, extents := writeObject(t, options, files)
				run := framesOf(t, readFrames(t, object), extents[1])
				require.Len(t, run, 3)
				content := []Extent{{0, mib - smallHeaderBytes}, {mib - smallHeaderBytes, 2*mib - smallHeaderBytes},
					{2*mib - smallHeaderBytes, 2*mib + mib/2}}
				for i, frame := range run {
					// The header's and the trailer's frame also hold content; each part is damaged once.
					offsets := map[string]uint64{"middle": frame.Offset + frame.Size/2, "checksum": frame.end() - 1}
					if frame.raw && i == 0 {
						offsets["header"] = frame.Offset + 20 + 600 // the extended header's payload
						offsets["header block"] = frame.Offset + 20 + 100
					}
					if frame.raw && i == 2 {
						offsets["trailer"] = frame.end() - 4 - 512 + 40
						offsets["trailer block"] = frame.end() - 4 - 1024 + 100
					}
					for part, offset := range offsets {
						t.Run(fmt.Sprintf("frame %d %s", i, part), func(t *testing.T) {
							bad := slices.Clone(object)
							bad[offset] ^= 0x01

							// Only the damaged member fails, and the error names the frame and the content in it.
							want := Extent{frame.Offset - extents[1].Start, frame.end() - extents[1].Start}
							_, data, _, err := readMember(bad, extents[1])
							var damage *DamageError
							require.ErrorAs(t, err, &damage)
							require.ErrorIs(t, err, compression.ErrCorrupt)
							require.Equal(t, want, damage.Frame)
							if damage.Content != (Extent{}) || part == "middle" && i > 0 {
								require.Equal(t, content[i], damage.Content)
							}
							require.True(t, bytes.HasPrefix(files[1].data, data[:min(len(data), int(content[i].Start))]))
							requireObject(t, bad, extents[:1], files[:1])
							requireObject(t, bad, extents[2:], files[2:])

							// The walk passes over the damage unless it hides the header, and does not decode
							// frames that hold content alone.
							members, complete, err := walk(bad)
							if err != nil {
								require.Zero(t, i)
								require.ErrorAs(t, err, &damage)
								require.Equal(t, Extent{frame.Offset, frame.end()}, damage.Frame)
								require.Len(t, members, 1)
								return
							}
							require.True(t, complete)
							require.Len(t, members, 3)
							require.Equal(t, extents[1], members[1].Extent)
							require.Equal(t, extents[2], members[2].Extent)
							requireMember(t, files[0], members[0].Header, members[0].Trailer)
							requireMember(t, files[2], members[2].Header, members[2].Trailer)
							if i == 1 {
								require.Nil(t, members[1].Damage)
								requireMember(t, files[1], members[1].Header, members[1].Trailer)
								return
							}
							require.Equal(t, Extent{frame.Offset, frame.end()}, members[1].Damage.Frame)
							require.Equal(t, content[i], members[1].Damage.Content)
							if i == 2 {
								require.Empty(t, members[1].Trailer)
								return
							}
							requireMember(t, files[1], files[1].header(), members[1].Trailer)
						})
					}
				}

				// Every damaged byte of a small member is found, whichever part of its frame it hits, unless a
				// compressed LZ4 block still decodes to the same content.
				small := extents[0]
				for offset := small.Start; offset < small.End; offset += 7 {
					bad := slices.Clone(object)
					bad[offset] ^= 0xFF
					_, data, _, err := readMember(bad, small)
					if format.algorithm != compression.LZ4 || !bytes.Equal(data, files[0].data) {
						require.Error(t, err, offset)
					}
					requireObject(t, bad, extents[2:], files[2:])
				}
			})
		}
	}
}

// TestDamagedVoid checks that a walk still finds the void flag of a member whose first frame is damaged.
func TestDamagedVoid(t *testing.T) {
	files := []testFile{{name: "void.jpg", data: text(3*mib, 1), void: true, readable: mib + 100}, {name: "after", data: text(100, 2)}}
	object, extents := writeObject(t, testOptions(compression.Zstd, true, mib), files)
	bad := slices.Clone(object)
	bad[mib/2] ^= 1
	members, complete, err := walk(bad)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, members, 2)
	require.NotNil(t, members[0].Damage)
	require.True(t, members[0].Trailer.Void)
	require.Equal(t, extents[1], members[1].Extent)
}

func TestFrameSizes(t *testing.T) {
	for _, format := range frameFormats {
		for _, frameBytes := range []int{1 * mib, 0, 128 * mib} {
			if frameBytes == 128*mib && testing.Short() {
				continue
			}
			t.Run(fmt.Sprintf("%s/%d", format.name, frameBytes/mib), func(t *testing.T) {
				// One full frame and a rest, from a source that repeats.
				full := frameBytes
				if full == 0 {
					full = compression.ChunkBytes
				}
				size := int64(full + 5000)
				pattern := text(mib, 1)
				source := func() io.Reader { return io.LimitReader(repeat(pattern), size) }
				options := testOptions(format.algorithm, format.enabled, frameBytes)
				options.Stream.Workers = 1
				var object bytes.Buffer
				w := NewWriter(&object, options)
				m, err := w.Open(Header{Name: "large.log", Info: testInfo{size: size, mode: 0o600, mtime: testTime}}, nil)
				require.NoError(t, err)
				_, err = io.Copy(m, source())
				require.NoError(t, err)
				require.NoError(t, m.Finish(make([]byte, 32)))
				require.NoError(t, w.Close())

				// The frames hold the frame size, and the content reads back.
				frames := compression.NewFrameReader(bytes.NewReader(object.Bytes()))
				info, err := frames.Next()
				require.NoError(t, err)
				require.Equal(t, uint64(full), info.ContentSize)
				extent, ok := m.Extent()
				require.True(t, ok)
				r, err := OpenMember(&object, int64(extent.End))
				require.NoError(t, err)
				requireSame(t, source(), r)
				_, err = r.Trailer()
				require.NoError(t, err)
			})
		}
	}
}

// repeat returns a reader of pattern without end.
func repeat(pattern []byte) io.Reader { return &repeater{pattern: pattern} }

type repeater struct {
	pattern []byte
	at      int
}

func (r *repeater) Read(p []byte) (int, error) {
	n := copy(p, r.pattern[r.at:])
	r.at = (r.at + n) % len(r.pattern)
	return n, nil
}

// requireSame requires two readers to give the same bytes.
func requireSame(t testing.TB, want, got io.Reader) {
	t.Helper()
	a, b := make([]byte, 256<<10), make([]byte, 256<<10)
	for {
		n, wantErr := io.ReadFull(want, a)
		m, gotErr := io.ReadFull(got, b)
		require.True(t, bytes.Equal(a[:n], b[:m]))
		require.Equal(t, wantErr, gotErr)
		if wantErr != nil {
			return
		}
	}
}

func TestTruncatedObject(t *testing.T) {
	for _, format := range frameFormats {
		t.Run(format.name, func(t *testing.T) {
			files := []testFile{
				{name: "a", data: text(5000, 1)},
				{name: "b.jpg", data: text(mib+5000, 2)},
				{name: "c.log", data: text(2*mib, 3), void: true, readable: 100},
				{name: "d", data: text(300, 4)},
			}
			object, extents := writeObject(t, testOptions(format.algorithm, format.enabled, mib), files)
			archiveEnd := uint64(len(object))
			object = compression.AppendPadding(object, 700)

			// Cut at every frame boundary, just around it and inside every frame.
			cuts := []uint64{0}
			for _, frame := range readFrames(t, object) {
				cuts = append(cuts, frame.Offset+1, frame.Offset+3, frame.Offset+7, frame.Offset+12, frame.Offset+frame.Size/2,
					frame.end()-5, frame.end()-1, frame.end())
			}
			for _, cut := range cuts {
				// The walk finds the members complete before the cut and no other.
				members, complete, err := walk(object[:cut])
				require.NoError(t, err, "cut at %d", cut)
				require.Equal(t, cut >= archiveEnd, complete, "cut at %d", cut)
				var want, got []Extent
				for _, extent := range extents {
					if extent.End <= cut {
						want = append(want, extent)
					}
				}
				for _, member := range members {
					got = append(got, member.Extent)
				}
				require.Equal(t, want, got, "cut at %d", cut)

				// A member the cut ends is truncated, whether the source or its stored size ends there.
				for i, extent := range extents {
					if cut <= extent.Start || cut >= extent.End {
						continue
					}
					_, _, _, err := readMember(object[:cut], extent)
					require.ErrorIs(t, err, compression.ErrTruncated, "%s cut at %d", files[i].name, cut)
					_, _, _, err = readMember(object, Extent{extent.Start, cut})
					require.ErrorIs(t, err, compression.ErrTruncated, "%s cut at %d", files[i].name, cut)
				}
			}
		})
	}
}

func TestSkippableFrames(t *testing.T) {
	// Skippable frames may stand between any two frames and after the end blocks.
	files := frameRuleFiles()
	object, extents := writeObject(t, testOptions(compression.LZ4, true, mib), files)
	frames := readFrames(t, object)
	var padded []byte
	moved := map[uint64]uint64{}
	for i, frame := range frames {
		padded = compression.AppendPadding(padded, compression.MinPaddingBytes+i)
		moved[frame.Offset] = uint64(len(padded))
		padded = append(padded, object[frame.Offset:frame.end()]...)
	}
	padded = compression.AppendPadding(compression.AppendPadding(padded, 4096), compression.MinPaddingBytes)
	members, complete, err := walk(padded)
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, members, len(files))
	moving := make([]Extent, len(files))
	for i, member := range members {
		require.Equal(t, moved[extents[i].Start], member.Extent.Start)
		moving[i] = member.Extent
	}
	requireObject(t, padded, moving, files)
}

func TestOpenMemberExtent(t *testing.T) {
	files := []testFile{{name: "a", data: text(5000, 1)}, {name: "b", data: text(5000, 2)}}
	object, extents := writeObject(t, testOptions(compression.Zstd, true, 0), files)

	// A stored size that does not end at the member's last frame is refused, in either direction.
	first := extents[0]
	for _, stored := range []int64{-1, 0, 1, int64(first.End) - 1} {
		_, err := openAll(object, stored)
		require.ErrorIs(t, err, compression.ErrTruncated, stored)
	}
	for _, stored := range []int64{int64(first.End) + 1, int64(extents[1].End), int64(len(object)) + 100} {
		_, err := openAll(object, stored)
		require.Error(t, err, stored)
		require.NotErrorIs(t, err, compression.ErrTruncated, stored)
		require.NotErrorIs(t, err, compression.ErrCorrupt, stored)
	}

	// The end-of-archive frame is not a member.
	_, err := OpenMember(bytes.NewReader(object[extents[1].End:]), int64(uint64(len(object))-extents[1].End))
	require.Error(t, err)

	// The trailer needs the whole content, and asking early does not harm the read.
	r, err := OpenMember(bytes.NewReader(object), int64(first.End))
	require.NoError(t, err)
	_, err = r.Trailer()
	require.Error(t, err)
	data := make([]byte, len(files[0].data))
	_, err = io.ReadFull(r, data)
	require.NoError(t, err)
	trailer, err := r.Trailer()
	require.NoError(t, err)
	requireMember(t, files[0], r.Header(), trailer)
	_, err = r.Read(data)
	require.Equal(t, io.EOF, err)
}

// openAll reads the member at the start of an object with a stored size.
func openAll(object []byte, stored int64) ([]byte, error) {
	r, err := OpenMember(bytes.NewReader(object), stored)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestSourceFailure(t *testing.T) {
	// A source's own failure reaches the caller as itself, never as damage or a cut object.
	files := []testFile{{name: "a.jpg", data: text(mib+5000, 1)}, {name: "b", data: text(5000, 2)}}
	object, extents := writeObject(t, testOptions(compression.Zstd, true, mib), files)
	errRead := errors.New("injected read failure")
	for cut := 0; cut < len(object); cut += 1 + len(object)/50 {
		source := func() io.Reader { return io.MultiReader(bytes.NewReader(object[:cut]), iotest.ErrReader(errRead)) }
		_, err := Walk(source(), nil, func(*WalkedMember) error { return nil })
		check := func(err error) {
			require.ErrorIs(t, err, errRead, cut)
			require.NotErrorIs(t, err, compression.ErrCorrupt, cut)
			require.NotErrorIs(t, err, compression.ErrTruncated, cut)
		}
		check(err)
		if uint64(cut) < extents[0].End {
			r, err := OpenMember(source(), int64(extents[0].End))
			if err == nil {
				_, err = io.ReadAll(r)
			}
			check(err)
		}
	}

	// The callback's failure ends the walk.
	calls := 0
	_, err := Walk(bytes.NewReader(object), nil, func(*WalkedMember) error { calls++; return errRead })
	require.ErrorIs(t, err, errRead)
	require.Equal(t, 1, calls)
}

// frame returns plaintext as frames of their own.
func frame(t testing.TB, parts ...[]byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := compression.NewStreamWriter(&out, compression.StreamOptions{Algorithm: compression.Zstd, Workers: 1})
	for i, part := range parts {
		if i%2 == 0 {
			require.NoError(t, w.Raw(uint64(len(part))))
		} else {
			require.NoError(t, w.Mark(func(uint64) {}))
		}
		_, err := w.Write(part)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return out.Bytes()
}

// chain encodes tar headers and content with the standard writer.
func chain(t testing.TB, header *tar.Header, content string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	require.NoError(t, w.WriteHeader(header))
	if header.Typeflag == tar.TypeReg {
		_, err := w.Write([]byte(content))
		require.NoError(t, err)
		require.NoError(t, w.Flush())
	}
	return append(out.Bytes(), make([]byte, -out.Len()&(blockBytes-1))...)
}

// extension returns an extended or global header that declares size and holds payload.
func extension(kind byte, size string, payload []byte) []byte {
	block := make([]byte, blockBytes)
	copy(block, "ext")
	copy(block[124:], size)
	block[156] = kind
	copy(block[257:], "ustar\x0000")
	return append(checked(block), payload...)
}

// plainFile returns the header block of an empty regular file.
func plainFile(name string) []byte {
	block := extension(tar.TypeReg, "00000000000", nil)
	copy(block, name+"\x00\x00\x00")
	return checked(block)
}

// checked sets the checksum of a header block.
func checked(block []byte) []byte {
	copy(block[148:], "        ")
	sum := 0
	for _, c := range block {
		sum += int(c)
	}
	copy(block[148:], fmt.Sprintf("%06o\x00 ", sum))
	return block
}

func TestHostileObjects(t *testing.T) {
	mtime := time.Unix(0, 2)
	file := func(name, content string) []byte {
		return chain(t, &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(content)), ModTime: mtime, Format: tar.FormatPAX}, content)
	}
	comment := func(text string) []byte {
		return chain(t, &tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": text}}, "")
	}
	const signed = "yatm.signature size=3 mtime_ns=2"
	valid := slices.Concat(file("a", "abc"), comment(signed))
	end := make([]byte, endBytes)

	// The fixture itself is a complete object, and a foreign global header before the trailer is ignored.
	for _, plain := range [][]byte{valid, slices.Concat(file("a", "abc"), comment("570cca48"), comment(signed))} {
		members, complete, err := walk(frame(t, plain, end))
		require.NoError(t, err)
		require.True(t, complete)
		require.Len(t, members, 1)
		data, err := openAll(frame(t, plain), int64(len(frame(t, plain))))
		require.NoError(t, err)
		require.Equal(t, "abc", string(data))
	}

	zeroes := func(n int) []byte { return make([]byte, n) }
	extended := func(size, records string) []byte {
		return extension('x', size, append([]byte(records), zeroes(blockBytes-len(records))...))
	}
	for _, tc := range []struct {
		name, want string
		plain      []byte
	}{
		{"no trailer", "no trailer", slices.Concat(file("a", "abc"), file("b", "abc"))},
		{"trailer of another size", "another file", slices.Concat(file("a", "abc"), comment("yatm.signature size=4 mtime_ns=2"))},
		{"trailer of another time", "another file", slices.Concat(file("a", "abc"), comment("yatm.signature size=3 mtime_ns=3"))},
		{"malformed trailer", "mtime_ns is missing", slices.Concat(file("a", "abc"), comment("yatm.signature size=3"))},
		{"data after the trailer", "data after its member's trailer", slices.Concat(valid, zeroes(512))},
		{"next member in the frame", "data after its member's trailer", slices.Concat(valid, valid)},
		{"path above the root", "path", slices.Concat(file("../a", "abc"), comment(signed))},
		{"absolute path", "path", slices.Concat(file("/a", "abc"), comment(signed))},
		{"symlink", "member type", chain(t, &tar.Header{Typeflag: tar.TypeSymlink, Name: "a", Linkname: "b"}, "")},
		{"trailer without a member", "member type", comment(signed)},
		{"one zero block", "second block", slices.Concat(zeroes(512), bytes.Repeat([]byte{1}, 512))},
		{"extension without a member", "no member", slices.Concat(extended("00000000020", "16 comment=abcd\n"), end)},
		{"extension above the limit", "metadata limit", slices.Concat(extension('x', "00010000000", nil), zeroes(4096))},
		{"extension size in base 256", "size encoding",
			slices.Concat(extension('x', "\x80\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x10", nil), zeroes(4096))},
		{"extension size not a number", "extension size", slices.Concat(extension('x', "nonsense", nil), zeroes(4096))},
		{"extension padding", "padding", slices.Concat(extension('x', "00000000020", bytes.Repeat([]byte{'x'}, 512)), end)},
		{"extensions above the limit", "metadata limit",
			slices.Concat(bytes.Repeat(extension('x', "00002000000", zeroes(512<<10)), 3), end)},
		{"empty extensions above the limit", "metadata limit",
			slices.Concat(bytes.Repeat(extension('x', "00000000000", nil), 4096), file("a", "abc"), comment(signed))},
		{"malformed extension records", "parse tar header", slices.Concat(extended("00000000020", "99999999999999 a"), file("a", "abc"))},
		{"sparse file", "sparse", slices.Concat(extended("00000000026", "22 GNU.sparse.major=1\n"), plainFile("a"), comment(signed))},
		{"xattr without a name", "xattr name", slices.Concat(extended("00000000022", "18 SCHILY.xattr.=\n"), plainFile("a"), comment(signed))},
		{"not a tar header", "member type", bytes.Repeat([]byte("y"), 4096)},
		{"oversized trailer", "extension size", slices.Concat(file("a", "abc"), extension('g', "77777777777", nil), zeroes(4096))},
		{"malformed trailer records", "parse tar trailer", slices.Concat(file("a", "abc"),
			extension('g', "00000000020", append([]byte("not a pax record"), zeroes(496)...)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each object is refused as its own fault, not as damage or a cut.
			_, _, walkErr := walk(frame(t, tc.plain, end))
			object := frame(t, tc.plain)
			_, openErr := openAll(object, int64(len(object)))
			for _, err := range []error{walkErr, openErr} {
				require.ErrorContains(t, err, tc.want)
				require.NotErrorIs(t, err, compression.ErrCorrupt)
				require.NotErrorIs(t, err, compression.ErrTruncated)
			}
		})
	}

	// Only a read checks the padding, which a walk passes over with the content.
	padding := frame(t, slices.Concat(file("a", "abc")[:4*blockBytes-1], []byte{1}, comment(signed)))
	_, err := openAll(padding, int64(len(padding)))
	require.ErrorContains(t, err, "padding is not zero")
	var listed []*WalkedMember
	_, err = Walk(bytes.NewReader(padding), func(int) {}, func(m *WalkedMember) error { listed = append(listed, m); return nil })
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Nil(t, listed[0].Damage)
	require.Nil(t, listed[0].SHA256, "a walk that reads the content leaves this member to a read of it")

	// Nothing but skippable frames may follow the end blocks, and they share their frame with nothing.
	for _, object := range [][]byte{frame(t, valid, end, valid), frame(t, valid, end, end), frame(t, valid, append(zeroes(1024), 1))} {
		_, complete, err := walk(object)
		require.Error(t, err)
		require.True(t, complete)
	}
}

// TestHostileLengths checks that lengths which the bytes do not back neither panic nor allocate more than
// one frame's window.
func TestHostileLengths(t *testing.T) {
	// Frames that declare the largest content and hold a block header, one block or nothing.
	zstdHeader := binary.LittleEndian.AppendUint32(nil, 0xFD2FB528)
	zstdHeader = binary.LittleEndian.AppendUint32(append(zstdHeader, 2<<6|1<<5|1<<2), 128<<20)
	huge := slices.Clone(zstdHeader)
	binary.LittleEndian.PutUint32(huge[5:], 128<<20+1)
	lz4Frame := frameOf(t, compression.LZ4)
	size := slices.Clone(lz4Frame)
	size[6]++ // the content size, which the header's checksum covers

	// A member that declares far more content than the object holds.
	info := testInfo{size: 1 << 62, mode: 0o600, mtime: testTime}
	encoded, err := encodeHeader(Header{Name: "a", Info: info})
	require.NoError(t, err)
	for name, object := range map[string][]byte{
		"zstd header alone":        zstdHeader,
		"zstd empty block":         append(slices.Clone(zstdHeader), 1, 0, 0, 0, 0, 0, 0),
		"zstd repeated byte block": append(slices.Clone(zstdHeader), 3|0<<3, 0, 16, 'x', 0, 0, 0, 0),
		"zstd above the maximum":   append(huge, make([]byte, 100)...),
		"lz4 header checksum":      size,
		"content never comes":      frame(t, encoded),
		"empty":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			members, complete, err := walk(object)
			_, openErr := openAll(object, int64(len(object)))
			runtime.ReadMemStats(&after)
			require.Empty(t, members)
			require.False(t, complete)
			require.Error(t, openErr)
			if err != nil {
				require.ErrorIs(t, err, compression.ErrCorrupt)
			}
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(2*130<<20), "two readers allocate a window each at most")
		})
	}
}

// frameOf returns one small frame of an algorithm.
func frameOf(t testing.TB, algorithm compression.Algorithm) []byte {
	t.Helper()
	var out bytes.Buffer
	w := compression.NewStreamWriter(&out, compression.StreamOptions{Algorithm: algorithm, Workers: 1})
	_, err := w.Write([]byte(strings.Repeat("content ", 100)))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return out.Bytes()
}

// FuzzRead reads arbitrary bytes as an object and as a member; neither may panic, and a walk never
// reports a member that does not read back unless it found damage in the object.
func FuzzRead(f *testing.F) {
	for _, format := range frameFormats {
		object, _ := writeObject(f, testOptions(format.algorithm, format.enabled, mib), []testFile{
			{name: "a", data: text(5000, 1)}, {name: "b.jpg", data: text(300, 2), void: true, readable: 10}, {name: "c"},
		})
		f.Add(object)
		f.Add(object[:len(object)/2])
	}
	f.Add(frame(f, encodeFixture(f), make([]byte, endBytes)))
	f.Fuzz(func(t *testing.T, object []byte) {
		members, _, _ := walk(object)
		for _, member := range members {
			if member.Extent.End > uint64(len(object)) || member.Extent.Start >= member.Extent.End {
				t.Fatalf("extent %+v lies outside %d bytes", member.Extent, len(object))
			}
			_, data, trailer, err := readMember(object, member.Extent)
			if err != nil && member.Damage == nil && !errors.Is(err, compression.ErrCorrupt) {
				t.Fatalf("a walked member does not read back: %v", err)
			}
			if err == nil && (int64(len(data)) != member.Header.Info.Size() || trailer.Void != member.Trailer.Void) {
				t.Fatalf("a walked member reads back differently")
			}
		}
		_, _ = openAll(object, int64(len(object)))
	})
}

// encodeFixture returns one member's plaintext.
func encodeFixture(t testing.TB) []byte {
	t.Helper()
	file := testFile{name: "a", data: []byte("abc")}
	header, err := encodeHeader(file.header())
	require.NoError(t, err)
	trailer, err := encodeTrailer(Trailer{Signature: signatureOf(file)})
	require.NoError(t, err)
	return slices.Concat(header, []byte("abc"), make([]byte, blockBytes-3), trailer)
}
