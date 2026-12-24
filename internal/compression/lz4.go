package compression

import (
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/pierrec/lz4/v4"
)

// LZ4 frame format constants, from the LZ4 frame format specification.
const (
	lz4Magic = 0x184D2204

	// lz4BlockBytes is the maximum block size compressed frames declare and the largest they have, and
	// lz4RawBlockBytes that of Raw frames, whose BD byte is lz4RawBlockBD: block maximum size code 6 is 1 MiB.
	lz4BlockBytes    = 4 << 20
	lz4RawBlockBytes = 1 << 20
	lz4RawBlockBD    = 6 << 4

	// FLG bits; the version occupies the two high bits and must be 1.
	lz4VersionShift = 6
	lz4IndepFlag    = 1 << 5
	lz4BlockSumFlag = 1 << 4
	lz4SizeFlag     = 1 << 3
	lz4SumFlag      = 1 << 2
	lz4ReservedFlag = 1 << 1
	lz4DictFlag     = 1 << 0

	lz4StoredBlock = 1 << 31 // block size word bit: the block is not compressed

	// Frame header: magic, FLG, BD, content size and the header checksum byte.
	lz4HeaderBytes = 4 + 1 + 1 + 8 + 1
)

// lz4Level maps the common levels to LZ4 compressors: Fastest and Default use the fast mode, Better
// the high-compression mode at pierrec's Level5 search depth and Best at its Level9, the deepest.
func lz4Level(level Level) lz4.CompressionLevel {
	switch level {
	case LevelBetter:
		return lz4.Level5
	case LevelBest:
		return lz4.Level9
	}
	return lz4.Fast
}

// lz4Encoder encodes chunks as LZ4 frames with pierrec's writer: independent blocks of at most 4 MiB,
// the content size and the content checksum. A block that does not shrink is stored. It is not safe for
// concurrent use.
type lz4Encoder struct {
	w    *lz4.Writer
	sink appendWriter
}

// appendWriter collects the frame the writer produces.
type appendWriter struct{ buf []byte }

func (a *appendWriter) Write(p []byte) (int, error) {
	a.buf = append(a.buf, p...)
	return len(p), nil
}

func newLZ4Encoder(level Level) (*lz4Encoder, error) {
	e := &lz4Encoder{}
	e.w = lz4.NewWriter(&e.sink)
	err := e.w.Apply(lz4.ConcurrencyOption(1), lz4.BlockSizeOption(lz4.Block4Mb),
		lz4.ChecksumOption(true), lz4.CompressionLevelOption(lz4Level(level)))
	if err != nil {
		return nil, fmt.Errorf("create lz4 writer failed, %w", err)
	}
	return e, nil
}

// appendFrame appends one frame holding src, which is not empty and at most MaxFrameBytes: pierrec omits
// the content size of an empty frame, and the reader requires it.
func (e *lz4Encoder) appendFrame(dst, src []byte) ([]byte, error) {
	e.sink.buf = dst
	defer func() { e.sink.buf = nil }()

	// Reset clears a failure left by an earlier chunk; Apply sets this chunk's content size.
	e.w.Reset(&e.sink)
	if err := e.w.Apply(lz4.SizeOption(uint64(len(src)))); err != nil {
		return dst, fmt.Errorf("set lz4 content size failed, %w", err)
	}
	if _, err := e.w.Write(src); err != nil {
		return dst, fmt.Errorf("write lz4 frame failed, %w", err)
	}
	if err := e.w.Close(); err != nil {
		return dst, fmt.Errorf("close lz4 frame failed, %w", err)
	}
	return e.sink.buf, nil
}

// appendLZ4Header appends the magic, a descriptor with the block maximum of bd and the content size, and
// the descriptor's checksum byte.
func appendLZ4Header(dst []byte, flags, bd byte, size uint64) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, lz4Magic)
	descriptor := len(dst)
	dst = append(dst, 1<<lz4VersionShift|flags, bd)
	dst = binary.LittleEndian.AppendUint64(dst, size)
	return append(dst, lz4HeaderChecksum(dst[descriptor:]))
}

// lz4HeaderChecksum is the second byte of the xxHash32 of the frame descriptor.
func lz4HeaderChecksum(descriptor []byte) byte {
	return byte(xxh32(descriptor) >> 8)
}

// xxHash32 primes.
const (
	xxPrime1 uint32 = 2654435761
	xxPrime2 uint32 = 2246822519
	xxPrime3 uint32 = 3266489917
	xxPrime4 uint32 = 668265263
	xxPrime5 uint32 = 374761393
)

// xxh32 returns the xxHash32 of b with seed 0, the checksum of LZ4 frames.
func xxh32(b []byte) uint32 {
	var d xxh32Digest
	d.reset()
	d.write(b)
	return d.sum()
}

// xxh32Digest computes an xxHash32 with seed 0 of bytes that come in pieces; reset starts one.
type xxh32Digest struct {
	lanes [4]uint32
	size  uint32
	// held keeps the bytes behind the last whole stripe of 16.
	held [16]byte
}

func (d *xxh32Digest) reset() {
	prime1 := xxPrime1 // its variable wraps around where a constant would overflow
	d.lanes, d.size = [4]uint32{prime1 + xxPrime2, xxPrime2, 0, -prime1}, 0
}

func (d *xxh32Digest) write(b []byte) {
	held := int(d.size % 16)
	d.size += uint32(len(b))
	if held > 0 {
		n := copy(d.held[held:], b)
		b = b[n:]
		if held+n < 16 {
			return
		}
		d.stripes(d.held[:])
	}
	whole := len(b) &^ 15
	d.stripes(b[:whole])
	copy(d.held[:], b[whole:])
}

func (d *xxh32Digest) stripes(b []byte) {
	v1, v2, v3, v4 := d.lanes[0], d.lanes[1], d.lanes[2], d.lanes[3]
	for ; len(b) >= 16; b = b[16:] {
		v1 = xxRound(v1, binary.LittleEndian.Uint32(b))
		v2 = xxRound(v2, binary.LittleEndian.Uint32(b[4:]))
		v3 = xxRound(v3, binary.LittleEndian.Uint32(b[8:]))
		v4 = xxRound(v4, binary.LittleEndian.Uint32(b[12:]))
	}
	d.lanes = [4]uint32{v1, v2, v3, v4}
}

func (d *xxh32Digest) sum() uint32 {
	h := xxPrime5
	if d.size >= 16 {
		h = bits.RotateLeft32(d.lanes[0], 1) + bits.RotateLeft32(d.lanes[1], 7) + bits.RotateLeft32(d.lanes[2], 12) + bits.RotateLeft32(d.lanes[3], 18)
	}
	h += d.size
	rest := d.held[:d.size%16]
	for ; len(rest) >= 4; rest = rest[4:] {
		h += binary.LittleEndian.Uint32(rest) * xxPrime3
		h = bits.RotateLeft32(h, 17) * xxPrime4
	}
	for _, c := range rest {
		h += uint32(c) * xxPrime5
		h = bits.RotateLeft32(h, 11) * xxPrime1
	}
	h ^= h >> 15
	h *= xxPrime2
	h ^= h >> 13
	h *= xxPrime3
	h ^= h >> 16
	return h
}

func xxRound(acc, input uint32) uint32 {
	return bits.RotateLeft32(acc+input*xxPrime2, 13) * xxPrime1
}
