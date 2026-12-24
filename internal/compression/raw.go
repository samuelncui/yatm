package compression

import (
	"encoding/binary"

	"github.com/cespare/xxhash/v2"
)

// Raw frames hold their content as it is, in blocks between which only headers and checksums lie, so a
// writer needs no more than the content's size to stream one, and a reader takes the content straight
// from its source. A reader must know a Raw frame by its header, because a compressed block may refer
// back to any block before it.
//
// A Raw Zstandard frame has a window of one block instead of a single segment, which compressed frames of
// this package always have. A Raw LZ4 frame declares blocks of 1 MiB, and a compressed one blocks of 4 MiB.

// rawFormat writes what surrounds the content of Raw frames, and checksums it.
type rawFormat interface {
	// blockBytes is the content of every block but a frame's last, and frameBytes the whole length of a
	// frame of size bytes of content.
	blockBytes() uint64
	frameBytes(size uint64) uint64
	// appendHeader starts a frame of size bytes of content.
	appendHeader(dst []byte, size uint64) []byte
	// appendBlock starts a block of size bytes.
	appendBlock(dst []byte, size uint64, last bool) []byte
	// add checksums the next bytes of the block.
	add(p []byte)
	// appendEnd ends the block, and the frame with its last one.
	appendEnd(dst []byte, last bool) []byte
}

func newRawFormat(algorithm Algorithm) rawFormat {
	if algorithm == LZ4 {
		f := new(lz4RawFormat)
		f.sum.reset()
		return f
	}
	return &zstdRawFormat{sum: xxhash.New()}
}

// rawFrames writes Raw frames piece by piece.
type rawFrames struct {
	format rawFormat
	write  func(p []byte)
	// frame and block are the content still missing from the open ones.
	frame, block uint64
	head         [maxRawHeader]byte
}

// maxRawHeader holds everything that lies between the content of two blocks, of which the last block of
// one frame and the first of the next have the most.
const maxRawHeader = 64

func (r *rawFrames) add(piece rawPiece) {
	head := r.head[:0]
	if piece.starts > 0 {
		r.frame = piece.starts
		head = r.format.appendHeader(head, r.frame)
	}
	for data := piece.data; len(data) > 0; {
		if r.block == 0 {
			r.block = min(r.frame, r.format.blockBytes())
			head = r.format.appendBlock(head, r.block, r.block == r.frame)
		}
		r.write(head)
		head = head[:0]

		// The content goes on as it is.
		n := min(uint64(len(data)), r.block)
		r.write(data[:n])
		r.format.add(data[:n])
		data = data[n:]
		r.block, r.frame = r.block-n, r.frame-n
		if r.block == 0 {
			head = r.format.appendEnd(head, r.frame == 0)
		}
	}
	r.write(head)
}

const (
	// The header of a Raw Zstandard frame: the magic number, a descriptor with a four-byte content size and
	// the checksum flag, the window descriptor of 128 KiB and the size.
	zstdRawDescriptor = 2<<6 | checksumFlag
	zstdRawWindow     = 7 << 3
	zstdRawHeader     = 4 + 1 + 1 + 4
)

// zstdRawFormat writes RFC 8878 Raw blocks. The checksum is the low four bytes of the frame's XXH64.
type zstdRawFormat struct{ sum *xxhash.Digest }

func (*zstdRawFormat) blockBytes() uint64 { return maxBlockBytes }

func (*zstdRawFormat) frameBytes(size uint64) uint64 { return RawFrameBytes(int(size)) }

func (f *zstdRawFormat) appendHeader(dst []byte, size uint64) []byte {
	f.sum.Reset()
	dst = binary.LittleEndian.AppendUint32(dst, zstdMagic)
	dst = append(dst, zstdRawDescriptor, zstdRawWindow)
	return binary.LittleEndian.AppendUint32(dst, uint32(size))
}

func (*zstdRawFormat) appendBlock(dst []byte, size uint64, last bool) []byte {
	header := uint32(size) << 3 // Block_Type 0 is Raw
	if last {
		header |= 1 // Last_Block
	}
	return append(dst, byte(header), byte(header>>8), byte(header>>16))
}

func (f *zstdRawFormat) add(p []byte) { _, _ = f.sum.Write(p) }

func (f *zstdRawFormat) appendEnd(dst []byte, last bool) []byte {
	if !last {
		return dst
	}
	return binary.LittleEndian.AppendUint32(dst, uint32(f.sum.Sum64()))
}

// RawFrameBytes returns the bytes a Raw Zstandard frame of size bytes of content occupies, at least one
// and at most MaxFrameBytes.
func RawFrameBytes(size int) uint64 {
	blocks := (size + maxBlockBytes - 1) / maxBlockBytes
	return uint64(zstdRawHeader + blocks*3 + size + 4)
}

// lz4RawFormat writes stored LZ4 blocks. The checksum is the frame's xxHash32.
type lz4RawFormat struct{ sum xxh32Digest }

func (*lz4RawFormat) blockBytes() uint64 { return lz4RawBlockBytes }

func (*lz4RawFormat) frameBytes(size uint64) uint64 {
	blocks := (size + lz4RawBlockBytes - 1) / lz4RawBlockBytes
	return lz4HeaderBytes + blocks*4 + size + 4 + 4
}

func (f *lz4RawFormat) appendHeader(dst []byte, size uint64) []byte {
	f.sum.reset()
	return appendLZ4Header(dst, lz4IndepFlag|lz4SizeFlag|lz4SumFlag, lz4RawBlockBD, size)
}

func (*lz4RawFormat) appendBlock(dst []byte, size uint64, _ bool) []byte {
	return binary.LittleEndian.AppendUint32(dst, uint32(size)|lz4StoredBlock)
}

func (f *lz4RawFormat) add(p []byte) { f.sum.write(p) }

func (f *lz4RawFormat) appendEnd(dst []byte, last bool) []byte {
	if !last {
		return dst
	}
	dst = binary.LittleEndian.AppendUint32(dst, 0) // the end mark
	return binary.LittleEndian.AppendUint32(dst, f.sum.sum())
}
