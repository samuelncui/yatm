package compression

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
)

// framedOptions returns the options of a framed tar object with a chosen frame size.
func framedOptions(algorithm Algorithm, frameBytes int) StreamOptions {
	return StreamOptions{Algorithm: algorithm, Workers: 2, FrameBytes: frameBytes}
}

func TestCheckFrameBytes(t *testing.T) {
	for _, tc := range []struct {
		bytes int64
		valid bool
	}{
		{0, false}, {-1 << 20, false}, {1<<20 - 1, false}, {1 << 20, true}, {1<<20 + 1, false}, {16 << 20, true},
		{17 << 20, true}, {128 << 20, true}, {128<<20 + 1, false}, {129 << 20, false},
	} {
		if err := CheckFrameBytes(tc.bytes); (err == nil) != tc.valid {
			t.Errorf("CheckFrameBytes(%d) = %v, want valid %t", tc.bytes, err, tc.valid)
		}
	}

	// A writer with a refused size fails at its first call and writes nothing.
	var out bytes.Buffer
	w := NewStreamWriter(&out, StreamOptions{Algorithm: Zstd, Workers: 1, FrameBytes: 129 << 20})
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("Write succeeded with a refused frame size")
	}
	if err := w.Close(); err == nil || out.Len() != 0 {
		t.Fatalf("Close = %v after %d bytes", err, out.Len())
	}
}

func TestFrameSizes(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, frameBytes := range []int{1 << 20, 3 << 20, MaxFrameBytes} {
			if frameBytes == MaxFrameBytes && testing.Short() {
				continue
			}

			// Every full frame holds the frame size, compressed or Raw, and the rest follows in a shorter one.
			data := bytes.Repeat(pseudoText(64<<10, 31), frameBytes>>16+1)[:frameBytes+1000]
			opts := framedOptions(algorithm, frameBytes)
			for _, raw := range []bool{false, true} {
				if raw && frameBytes == MaxFrameBytes {
					continue // the size field, the only size-dependent part, is the compressed frame's
				}
				stream := mustWrite(t, opts, []part{{data: data, raw: raw}})
				if bound := opts.Bound(uint64(len(data))); uint64(len(stream)) > bound {
					t.Fatalf("frame size %d raw=%t: %d stream bytes above the %d-byte bound", frameBytes, raw, len(stream), bound)
				}
				frames, plain, err := readFrames(stream, true)
				if err != nil || !bytes.Equal(plain, data) || len(frames) != 2 {
					t.Fatalf("frame size %d raw=%t: %d frames, %d bytes, %v", frameBytes, raw, len(frames), len(plain), err)
				}
				if frames[0].ContentSize != uint64(frameBytes) || frames[1].ContentSize != 1000 ||
					frames[0].PlainOffset != 0 || frames[1].PlainOffset != uint64(frameBytes) {
					t.Fatalf("frame size %d raw=%t: frames %+v", frameBytes, raw, frames)
				}
			}
		}
	})
}

func TestRawFrameChecksums(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, size := range []int{1, 255, 256, 65791, 65792, maxBlockBytes + 1, lz4BlockBytes, lz4BlockBytes + 1} {
			plain := randomBytes(size, uint64(size))
			frame := mustWrite(t, framedOptions(algorithm, 0), []part{{data: plain, raw: true}})
			if _, got, err := readFrames(frame, true); err != nil || !bytes.Equal(got, plain) {
				t.Fatalf("size %d: decoded %d bytes, %v", size, len(got), err)
			}

			// A changed byte behind the header is found, wherever it is, and the next frame is still reached.
			for _, offset := range []int{lz4HeaderBytes, max(len(frame)-10, lz4HeaderBytes), len(frame) - 1} {
				bad := append(slices.Clone(frame), frame...)
				bad[offset] ^= 0x10
				r := NewFrameReader(bytes.NewReader(bad))
				if _, err := r.Next(); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Decode(io.Discard); !errors.Is(err, ErrCorrupt) {
					t.Fatalf("size %d flip at %d: %v, want corruption", size, offset, err)
				}
				if _, err := r.SkipDamaged(); err != nil {
					t.Fatal(err)
				}
				if info, err := r.Next(); err != nil || info.Offset != uint64(len(frame)) {
					t.Fatalf("size %d flip at %d: next frame %+v, %v", size, offset, info, err)
				}
			}
		}
	})
}

// TestBoundLevels checks that incompressible content stays within the bound at every level: the levels
// split a frame into blocks of different sizes.
func TestBoundLevels(t *testing.T) {
	random := randomBytes(3<<20+5, 32)
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, level := range []Level{LevelDefault, LevelFastest, LevelBetter, LevelBest} {
			for _, raw := range []bool{false, true} {
				opts := framedOptions(algorithm, 1<<20)
				opts.Level = level
				stream := mustWrite(t, opts, []part{{data: random, raw: raw}})
				if bound := opts.Bound(uint64(len(random))); uint64(len(stream)) > bound {
					t.Fatalf("level %d raw=%t: %d stream bytes above the %d-byte bound", level, raw, len(stream), bound)
				}
			}
			options := StreamOptions{Algorithm: algorithm, Level: level, Workers: 1}
			whole := mustWrite(t, options, []part{{data: random}})
			if bound := options.Bound(uint64(len(random))); uint64(len(whole)) > bound {
				t.Fatalf("level %d: %d stream bytes above the %d-byte default bound", level, len(whole), bound)
			}
		}
	})
}

func TestSkipDamaged(t *testing.T) {
	forAlgorithms(t, func(t *testing.T, algorithm Algorithm) {
		for _, raw := range []bool{false, true} {
			parts := []part{{data: pseudoText(5000, 33)}, {data: pseudoText(300000, 34), raw: raw}, {data: []byte("after")}}
			stream := mustWrite(t, framedOptions(algorithm, 0), parts)
			frames, _, err := readFrames(stream, false)
			if err != nil {
				t.Fatal(err)
			}

			// A damaged payload names its frame, and the frames around it stay readable.
			second := frames[1]
			bad := slices.Clone(stream)
			bad[second.Offset+second.Size/2] ^= 1
			r := NewFrameReader(bytes.NewReader(bad))
			var plain bytes.Buffer
			for range 2 {
				if _, err = r.Next(); err != nil {
					t.Fatal(err)
				}
				_, err = r.Decode(&plain)
			}
			var damaged *FrameError
			if !errors.As(err, &damaged) || !errors.Is(err, ErrCorrupt) {
				t.Fatalf("raw=%t: decode error = %v", raw, err)
			}
			want := second
			want.Size = 0
			if damaged.Frame != want {
				t.Fatalf("raw=%t: damaged frame = %+v, want %+v", raw, damaged.Frame, want)
			}
			if info, err := r.SkipDamaged(); err != nil || info != second || r.Offset() != frames[2].Offset {
				t.Fatalf("raw=%t: SkipDamaged = %+v, %v at %d, want %+v", raw, info, err, r.Offset(), second)
			}
			plain.Reset()
			if info, err := r.Next(); err != nil || info.PlainOffset != 305000 {
				t.Fatalf("raw=%t: next frame %+v, %v", raw, info, err)
			}
			if _, err := r.Decode(&plain); err != nil || plain.String() != "after" {
				t.Fatalf("raw=%t: next frame holds %q, %v", raw, plain.String(), err)
			}
			if _, err := r.SkipDamaged(); err == nil {
				t.Fatalf("raw=%t: SkipDamaged without damage succeeded", raw)
			}
		}

		// A frame cut short keeps its failure, since it has no end.
		stream := mustWrite(t, framedOptions(algorithm, 0), []part{{data: pseudoText(300000, 35)}})
		r := NewFrameReader(bytes.NewReader(stream[:len(stream)-10]))
		if _, err := r.Next(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Decode(io.Discard); !errors.Is(err, ErrTruncated) {
			t.Fatalf("cut frame: %v", err)
		}
		if _, err := r.SkipDamaged(); !errors.Is(err, ErrTruncated) {
			t.Fatalf("SkipDamaged after a cut = %v", err)
		}
		if _, err := r.Next(); !errors.Is(err, ErrTruncated) {
			t.Fatalf("Next after a cut = %v", err)
		}
	})
}

// TestFrameHeaders pins what each kind of frame says about itself, because released tools differ in what else
// they read: lz4 1.9.4 loses its place behind a compressed frame that has block checksums but no content
// checksum. A reader tells Raw frames from compressed ones by these headers.
func TestFrameHeaders(t *testing.T) {
	const size = 300000
	for _, tc := range []struct {
		algorithm Algorithm
		raw       bool
		header    []byte // behind the magic number, up to the content size
	}{
		{Zstd, false, []byte{2<<6 | singleSegmentFlag | checksumFlag}},
		{Zstd, true, []byte{2<<6 | checksumFlag, 7 << 3}},                                          // a window of 128 KiB
		{LZ4, false, []byte{1<<lz4VersionShift | lz4IndepFlag | lz4SizeFlag | lz4SumFlag, 7 << 4}}, // blocks of 4 MiB
		{LZ4, true, []byte{1<<lz4VersionShift | lz4IndepFlag | lz4SizeFlag | lz4SumFlag, 6 << 4}},  // blocks of 1 MiB
	} {
		frame := mustWrite(t, framedOptions(tc.algorithm, 0), []part{{data: pseudoText(size, 1), raw: tc.raw}})
		if got := frame[4:][:len(tc.header)]; !bytes.Equal(got, tc.header) {
			t.Fatalf("%s raw=%t: header %x, want %x", tc.algorithm, tc.raw, got, tc.header)
		}
		if got := binary.LittleEndian.Uint32(frame[4+len(tc.header):]); got != size {
			t.Fatalf("%s raw=%t: declared size %d, want %d", tc.algorithm, tc.raw, got, size)
		}
	}
}
