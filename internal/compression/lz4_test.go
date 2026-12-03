package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/pierrec/lz4/v4"
)

func TestXXH32(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want uint32
	}{
		{"", 0x02CC5D05},
		{"a", 0x550D7456},
		{"abc", 0x32D153FF},
		{"Nobody inspects the spammish repetition", 0xE2293B2F},
	} {
		if got := xxh32([]byte(tc.in)); got != tc.want {
			t.Errorf("xxh32(%q) = %#08x, want %#08x", tc.in, got, tc.want)
		}
	}
}

func testLZ4RawFrames(t *testing.T) {
	for _, size := range []int{1, 255, lz4BlockBytes - 1, lz4BlockBytes, lz4BlockBytes + 1, 2 * lz4BlockBytes, ChunkBytes} {
		plain := randomBytes(size, uint64(size))
		frame := appendLZ4RawFrame(nil, plain)

		// A 15-byte header, one 4-byte word per 4 MiB block and the 4-byte end mark; no checksums.
		blocks := (size + lz4BlockBytes - 1) / lz4BlockBytes
		if want := lz4HeaderBytes + 4*blocks + size + 4; len(frame) != want {
			t.Fatalf("size %d: frame has %d bytes, want %d", size, len(frame), want)
		}

		// pierrec's reader and the frame reader both accept it as one checksum-free frame.
		if got, err := io.ReadAll(lz4.NewReader(bytes.NewReader(frame))); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size %d: pierrec decoded %d bytes, %v", size, len(got), err)
		}
		frames, got, err := readFrames(frame, true)
		want := []FrameInfo{{Size: uint64(len(frame)), Algorithm: LZ4, ContentSize: uint64(size)}}
		if err != nil || !bytes.Equal(got, plain) || !slices.Equal(frames, want) {
			t.Fatalf("size %d: frames %+v, %d bytes, %v", size, frames, len(got), err)
		}
	}
}

// lz4BlockOffsets returns the offset of each block size word and of the end mark in a whole LZ4 frame.
func lz4BlockOffsets(t *testing.T, frame []byte) []uint64 {
	t.Helper()
	flg := frame[4]
	offset := uint64(lz4HeaderBytes)
	if flg&lz4SizeFlag == 0 {
		offset -= 8
	}
	var offsets []uint64
	for {
		offsets = append(offsets, offset)
		word := binary.LittleEndian.Uint32(frame[offset:])
		if word == 0 {
			return offsets
		}
		offset += 4 + uint64(word&^lz4StoredBlock)
		if flg&lz4BlockSumFlag != 0 {
			offset += 4
		}
	}
}

// lz4Frame builds a frame with a descriptor of the given flags, block-size byte and optional content
// size, a correct header checksum and the body appended as is.
func lz4Frame(flg, bd byte, size *uint64, body ...[]byte) []byte {
	frame := binary.LittleEndian.AppendUint32(nil, lz4Magic)
	frame = append(frame, flg, bd)
	if size != nil {
		frame = binary.LittleEndian.AppendUint64(frame, *size)
	}
	frame = append(frame, lz4HeaderChecksum(frame[4:]))
	return slices.Concat(append([][]byte{frame}, body...)...)
}

func word(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

func TestLZ4Malformed(t *testing.T) {
	const indep, version, sized = lz4IndepFlag, 1 << lz4VersionShift, lz4SizeFlag
	bd64k := byte(4 << 4)
	five, six, big := uint64(5), uint64(6), uint64(70000)
	hello := []byte("hello")
	wrongSum := word(xxh32(hello) ^ 1)

	// Each frame is malformed at its header (Next fails), at its structure (Skip fails) or only in its
	// content (Skip succeeds and Decode fails). All of them are corruption.
	cases := []struct {
		name  string
		frame []byte
		fails string // "header", "skip" or "decode"
	}{
		{"version 0", lz4Frame(indep|sized, bd64k, &five, word(0)), "header"},
		{"version 2", lz4Frame(2<<lz4VersionShift|indep|sized, bd64k, &five, word(0)), "header"},
		{"reserved FLG bit", lz4Frame(version|indep|sized|lz4ReservedFlag, bd64k, &five, word(0)), "header"},
		{"reserved BD bit 7", lz4Frame(version|indep|sized, bd64k|0x80, &five, word(0)), "header"},
		{"reserved BD low bit", lz4Frame(version|indep|sized, bd64k|1, &five, word(0)), "header"},
		{"block size code 3", lz4Frame(version|indep|sized, 3<<4, &five, word(0)), "header"},
		{"dictionary ID", lz4Frame(version|indep|sized|lz4DictFlag, bd64k, &five, word(0)), "header"},
		{"no content size", lz4Frame(version|indep, bd64k, nil, word(5|lz4StoredBlock), hello, word(0)), "header"},
		{"bad header checksum", func() []byte {
			f := lz4Frame(version|indep|sized, bd64k, &five, word(0))
			f[14] ^= 1
			return f
		}(), "header"},
		{"block above the declared maximum", lz4Frame(version|indep|sized, bd64k, &big, word(70000), make([]byte, 70000), word(0)), "skip"},
		{"stored block above the declared maximum", lz4Frame(version|indep|sized, bd64k, &big,
			word(70000|lz4StoredBlock), make([]byte, 70000), word(0)), "skip"},
		{"content size too small", lz4Frame(version|indep|sized, bd64k, &five, word(6|lz4StoredBlock), []byte("hello!"), word(0)), "decode"},
		{"content size too large", lz4Frame(version|indep|sized, bd64k, &six, word(5|lz4StoredBlock), hello, word(0)), "decode"},
		{"content checksum", lz4Frame(version|indep|sized|lz4SumFlag, bd64k, &five, word(5|lz4StoredBlock), hello, word(0), wrongSum), "decode"},
		{"block checksum", lz4Frame(version|indep|sized|lz4BlockSumFlag, bd64k, &five, word(5|lz4StoredBlock), hello, wrongSum, word(0)), "decode"},
		{"undecodable block", lz4Frame(version|indep|sized, bd64k, &five, word(8), bytes.Repeat([]byte{0xFF}, 8), word(0)), "decode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, decode := range []bool{false, true} {
				r := NewFrameReader(bytes.NewReader(tc.frame))
				_, err := r.Next()
				if tc.fails != "header" && err != nil {
					t.Fatalf("Next: %v", err)
				}
				if err == nil {
					if decode {
						_, err = r.Decode(io.Discard)
					} else {
						_, err = r.Skip()
					}
				}
				wantErr := tc.fails == "header" || tc.fails == "skip" || decode
				if wantErr != (err != nil) || wantErr && !errors.Is(err, ErrCorrupt) {
					t.Fatalf("decode %t: %v, want corruption %t", decode, err, wantErr)
				}
			}
			if _, err := io.ReadAll(NewStreamReader(bytes.NewReader(tc.frame))); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("stream reader: %v, want corruption", err)
			}
		})
	}
}

func TestStreamReaderMixedFormats(t *testing.T) {
	zstdPlain := slices.Concat(pseudoText(5000, 1), randomBytes(300, 2))
	lz4Plain := slices.Concat(pseudoText(7000, 3), randomBytes(900, 4))
	zstdStream, _ := writeParts(t, testOptions(Zstd), []part{{data: pseudoText(5000, 1)}, {data: randomBytes(300, 2), raw: true}})
	lz4Stream, _ := writeParts(t, testOptions(LZ4), []part{{data: pseudoText(7000, 3)}, {data: randomBytes(900, 4), raw: true}})

	var stream, want []byte
	var kinds []Algorithm
	add := func(frames, plain []byte, algorithms ...Algorithm) {
		stream = append(stream, frames...)
		want = append(want, plain...)
		kinds = append(kinds, algorithms...)
	}
	add(appendSkippable(nil, 0x184D2A50, []byte("skip")), nil, "")
	add(lz4Stream, lz4Plain, LZ4, LZ4)
	add(zstdStream, zstdPlain, Zstd, Zstd)
	add(appendSkippable(nil, 0x184D2A5F, make([]byte, 99)), nil, "")
	add(lz4Stream, lz4Plain, LZ4, LZ4)

	if got := decodeAll(t, stream); !bytes.Equal(got, want) {
		t.Fatalf("stream reader returned %d bytes, want %d", len(got), len(want))
	}
	skipped, _, err := readFrames(stream, false)
	if err != nil {
		t.Fatal(err)
	}
	decoded, plain, err := readFrames(stream, true)
	if err != nil || !bytes.Equal(plain, want) || !slices.Equal(skipped, decoded) {
		t.Fatalf("decoded %d bytes, %v; skip equals decode: %t", len(plain), err, slices.Equal(skipped, decoded))
	}
	var gotKinds []Algorithm
	var offset uint64
	for _, f := range decoded {
		gotKinds = append(gotKinds, f.Algorithm)
		if f.Offset != offset || f.Skippable != (f.Algorithm == "") {
			t.Fatalf("frame %+v at offset %d", f, offset)
		}
		offset += f.Size
	}
	if !slices.Equal(gotKinds, kinds) || offset != uint64(len(stream)) {
		t.Fatalf("frame algorithms %v, want %v; sizes sum to %d of %d", gotKinds, kinds, offset, len(stream))
	}
}
