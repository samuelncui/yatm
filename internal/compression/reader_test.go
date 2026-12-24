package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
)

func TestRawFrames(t *testing.T) {
	t.Run("zstd", testZstdRawFrames)
	t.Run("lz4", testLZ4RawFrames)
}

func testZstdRawFrames(t *testing.T) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	for _, size := range []int{1, 255, maxBlockBytes, maxBlockBytes + 1, 2 * maxBlockBytes, ChunkBytes} {
		plain := randomBytes(size, uint64(size))
		frame := rawFrame(Zstd, plain)

		// A 10-byte header, one 3-byte header per 128 KiB block and the content checksum.
		blocks := (size + maxBlockBytes - 1) / maxBlockBytes
		if want := 10 + 3*blocks + size + 4; len(frame) != want {
			t.Fatalf("size %d: frame has %d bytes, want %d", size, len(frame), want)
		}

		// klauspost's decoder and the frame reader both accept it as one frame.
		if got, err := dec.DecodeAll(frame, nil); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size %d: klauspost decoded %d bytes, %v", size, len(got), err)
		}
		frames, got, err := readFrames(frame, true)
		want := []FrameInfo{{Size: uint64(len(frame)), Algorithm: Zstd, ContentSize: uint64(size)}}
		if err != nil || !bytes.Equal(got, plain) || !slices.Equal(frames, want) {
			t.Fatalf("size %d: frames %+v, %d bytes, %v", size, frames, len(got), err)
		}

		// A frame without the checksum, which this writer never makes, goes through the decoder and reads as well.
		unchecked := slices.Clone(frame[:len(frame)-4])
		unchecked[4] &^= checksumFlag
		if _, got, err := readFrames(unchecked, true); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("size %d without a checksum: %d bytes, %v", size, len(got), err)
		}
	}
}

func TestFrameReaderTruncation(t *testing.T) {
	forAlgorithms(t, testFrameReaderTruncation)
}

func testFrameReaderTruncation(t *testing.T, algorithm Algorithm) {
	// Multi-block compressed and Raw frames, small checksummed frames and a skippable frame.
	block := maxBlockBytes
	if algorithm == LZ4 {
		block = lz4BlockBytes
	}
	repeated := bytes.Repeat([]byte("yatm frame "), 2*block/11+5)
	stream, _ := writeParts(t, testOptions(algorithm), []part{
		{data: repeated},
		{data: randomBytes(1000, 3)},
		{data: randomBytes(block+10, 4), raw: true},
		{data: []byte("raw"), raw: true},
	})
	stream = appendSkippable(stream, 0x184D2A53, []byte("note"))
	frames, plain, err := readFrames(stream, true)
	if err != nil {
		t.Fatal(err)
	}

	// Cuts near every block boundary are checked: a Zstandard raw frame of more than 65791 bytes has a
	// 9-byte header and its second block header follows the first block; LZ4 block words are parsed.
	for i, f := range frames {
		segment := stream[f.Offset : f.Offset+f.Size]
		boundaries := []uint64{9 + 3 + maxBlockBytes}
		if algorithm == LZ4 && !f.Skippable {
			boundaries = lz4BlockOffsets(t, segment)
		}
		stride := max(1021, f.Size/64)
		for cut := uint64(0); cut <= f.Size; cut++ {
			near := cut < 64 || f.Size-cut < 64 || cut%stride == 0
			for _, b := range boundaries {
				near = near || cut+4 >= b && cut <= b+8
			}
			if f.Size > 8192 && !near {
				continue
			}
			for _, decode := range []bool{false, true} {
				checkCut(t, segment[:cut], cut == f.Size, decode, i)
			}
		}
	}

	// Through the stream reader, a cut at a frame boundary is a clean end and any other cut is truncated.
	var end, plainEnd uint64
	for _, f := range frames {
		got, err := io.ReadAll(NewStreamReader(bytes.NewReader(stream[:end])))
		if err != nil || !bytes.Equal(got, plain[:plainEnd]) {
			t.Fatalf("cut at boundary %d: %d bytes, %v", end, len(got), err)
		}
		if _, err := io.ReadAll(NewStreamReader(bytes.NewReader(stream[:end+1]))); !errors.Is(err, ErrTruncated) {
			t.Fatalf("cut at %d: %v, want truncation", end+1, err)
		}
		end += f.Size
		plainEnd += f.ContentSize
	}
}

// checkCut reads a frame cut to len(segment) bytes: no bytes end cleanly, a complete frame reads
// whole and anything else is truncated.
func checkCut(t *testing.T, segment []byte, complete, decode bool, frame int) {
	t.Helper()
	r := NewFrameReader(bytes.NewReader(segment))
	_, err := r.Next()
	if err == nil {
		if decode {
			_, err = r.Decode(io.Discard)
		} else {
			_, err = r.Skip()
		}
	}
	switch {
	case len(segment) == 0:
		if err != io.EOF {
			t.Fatalf("frame %d cut at 0: %v, want io.EOF", frame, err)
		}
	case complete:
		if err != nil {
			t.Fatalf("frame %d complete: %v", frame, err)
		}
		if _, err := r.Next(); err != io.EOF {
			t.Fatalf("frame %d complete: next %v, want io.EOF", frame, err)
		}
	default:
		if !errors.Is(err, ErrTruncated) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("frame %d cut at %d (decode %t): %v, want truncation", frame, len(segment), decode, err)
		}
	}
}

func TestFrameReaderCorruption(t *testing.T) {
	forAlgorithms(t, testFrameReaderCorruption)
}

func testFrameReaderCorruption(t *testing.T, algorithm Algorithm) {
	stream, _ := writeParts(t, testOptions(algorithm), []part{{data: pseudoText(300000, 5)}, {data: randomBytes(5000, 6)}})
	frames, _, err := readFrames(stream, false)
	if err != nil {
		t.Fatal(err)
	}

	// A flipped payload byte fails decoding or the checksum, and a flipped checksum fails the checksum.
	// A first block payload starts after a frame header of at most 15 bytes and its block header.
	second := frames[1].Offset
	for _, offset := range []uint64{20, frames[0].Size - 1, second + 20, second + frames[1].Size - 2} {
		bad := slices.Clone(stream)
		bad[offset] ^= 0x5A
		_, err := io.ReadAll(NewStreamReader(bytes.NewReader(bad)))
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("flip at %d: %v, want corruption", offset, err)
		}
	}
	wantChecksum := zstd.ErrCRCMismatch
	if algorithm == LZ4 {
		wantChecksum = lz4.ErrInvalidFrameChecksum
	}
	bad := slices.Clone(stream)
	bad[frames[0].Size-1] ^= 1
	if _, err := io.ReadAll(NewStreamReader(bytes.NewReader(bad))); !errors.Is(err, wantChecksum) {
		t.Fatalf("checksum flip: %v, want a checksum mismatch", err)
	}

	// Any inverted byte of a small stream is detected as corruption, or as truncation when a size grows, unless
	// a compressed LZ4 block still decodes to the same content.
	small, _ := writeParts(t, testOptions(algorithm), []part{{data: []byte("hello")}, {data: pseudoText(2000, 7)}})
	content := append([]byte("hello"), pseudoText(2000, 7)...)
	for i := range small {
		bad := slices.Clone(small)
		bad[i] ^= 0xFF
		got, err := io.ReadAll(NewStreamReader(bytes.NewReader(bad)))
		same := algorithm == LZ4 && err == nil && bytes.Equal(got, content)
		if !same && !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrTruncated) {
			t.Fatalf("inverted byte %d: %v", i, err)
		}
	}
}

func TestFrameReaderSourceError(t *testing.T) {
	forAlgorithms(t, testFrameReaderSourceError)
}

func testFrameReaderSourceError(t *testing.T, algorithm Algorithm) {
	// Multi-block compressed and Raw frames with their headers, block headers, payloads and checksums.
	stream, _ := writeParts(t, testOptions(algorithm), []part{
		{data: pseudoText(2*maxBlockBytes+100, 9)},
		{data: randomBytes(maxBlockBytes+10, 10), raw: true},
		{data: []byte("tail")},
	})
	frames, _, err := readFrames(stream, false)
	if err != nil {
		t.Fatal(err)
	}

	// A source read failure is returned as itself, never as corruption or truncation, so callers can
	// classify a medium error.
	errRead := errors.New("injected read failure")
	check := func(what string, cut uint64, err error) {
		t.Helper()
		if !errors.Is(err, errRead) || errors.Is(err, ErrCorrupt) || errors.Is(err, ErrTruncated) {
			t.Fatalf("%s failing at %d: %v, want the source error", what, cut, err)
		}
	}
	for _, f := range frames {
		for cut := f.Offset; cut < f.Offset+f.Size; cut++ {
			near := cut-f.Offset < 64 || f.Offset+f.Size-cut < 64 || cut%997 == 0
			if !near {
				continue
			}
			source := func() io.Reader { return io.MultiReader(bytes.NewReader(stream[:cut]), iotest.ErrReader(errRead)) }
			for _, decode := range []bool{false, true} {
				r := NewFrameReader(source())
				var err error
				for err == nil {
					if _, err = r.Next(); err != nil {
						break
					}
					if decode {
						_, err = r.Decode(io.Discard)
					} else {
						_, err = r.Skip()
					}
				}
				check(map[bool]string{false: "skip", true: "decode"}[decode], cut, err)
			}
			_, err := io.ReadAll(NewStreamReader(source()))
			check("stream", cut, err)
		}
	}
}

func TestFrameReaderRequiresContentSize(t *testing.T) {
	plain := pseudoText(3*maxBlockBytes+100, 8)

	// klauspost's streaming encoder and pierrec's default writer declare no content size.
	var zstdFrame bytes.Buffer
	enc, err := zstd.NewWriter(&zstdFrame, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	var lz4Frame bytes.Buffer
	w := lz4.NewWriter(&lz4Frame)
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// A declared size above MaxFrameBytes is rejected from the header alone.
	zstdHuge := binary.LittleEndian.AppendUint32(nil, zstdMagic)
	zstdHuge = append(zstdHuge, 2<<6|singleSegmentFlag)
	zstdHuge = binary.LittleEndian.AppendUint32(zstdHuge, MaxFrameBytes+1)
	lz4Huge := appendLZ4Header(nil, lz4IndepFlag|lz4SizeFlag, lz4RawBlockBD, MaxFrameBytes+1)

	for name, frame := range map[string][]byte{"zstd": zstdFrame.Bytes(), "lz4": lz4Frame.Bytes(),
		"zstd above maximum": zstdHuge, "lz4 above maximum": lz4Huge} {
		r := NewFrameReader(bytes.NewReader(frame))
		if _, err := r.Next(); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s: Next = %v, want corruption", name, err)
		}
		if _, err := io.ReadAll(NewStreamReader(bytes.NewReader(frame))); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("%s: stream reader = %v, want corruption", name, err)
		}
	}
}

func TestFrameReaderZstdSizeMismatch(t *testing.T) {
	// The declared size follows the two descriptors of a Raw frame.
	for _, declared := range []byte{4, 6} {
		frame := rawFrame(Zstd, []byte("hello"))
		frame[6] = declared
		r := NewFrameReader(bytes.NewReader(frame))
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Decode(io.Discard); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("declared %d for 5 bytes: %v, want corruption", declared, err)
		}
	}
}

func TestFramePlaintext(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		// Plaintext yields a frame's checked content and ends at the frame end, where Next continues.
		text := pseudoText(100000, 14)
		stream := mustWrite(t, testOptions(algorithm), []part{{data: text}, {data: []byte("raw"), raw: true}})
		stream = AppendPadding(stream, MinPaddingBytes)
		r := NewFrameReader(bytes.NewReader(stream))
		var plain []byte
		for {
			info, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := r.Plaintext()
			if info.Skippable {
				if err == nil {
					t.Fatal("a skippable frame returned plaintext")
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(data)
			if err != nil || uint64(len(got)) != info.ContentSize {
				t.Fatalf("frame plaintext = %d bytes, %v; want %d", len(got), err, info.ContentSize)
			}
			plain = append(plain, got...)
		}
		if !bytes.Equal(plain, append(text, "raw"...)) {
			t.Fatalf("plaintext = %d bytes", len(plain))
		}
	})
}

func TestFrameReaderUnknownMagic(t *testing.T) {
	r := NewFrameReader(bytes.NewReader([]byte("not a frame")))
	if _, err := r.Next(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unknown magic: %v", err)
	}
	if _, err := r.Next(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("error is not sticky: %v", err)
	}
}

// appendSkippable appends a skippable frame with the given magic and payload.
func appendSkippable(dst []byte, magic uint32, payload []byte) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, magic)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(payload)))
	return append(dst, payload...)
}
