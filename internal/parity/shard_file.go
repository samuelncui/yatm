package parity

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Shard files hold one shard each in a series' scratch directory: the shard's bytes in blocks of
// 1 MiB, the last one possibly shorter, each followed by its CRC32C (Castagnoli) in little-endian
// order. The length of the file therefore tells the length of the shard.
const (
	blockBytes = 1 << 20
	sumBytes   = crc32.Size
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// blockBuffers holds buffers of one block and its CRC32C.
var blockBuffers = sync.Pool{New: func() any { return new([blockBytes + sumBytes]byte) }}

// DamagedShardError reports a block of a shard file whose bytes do not match their CRC32C.
type DamagedShardError struct {
	// Shard is the name of the shard file.
	Shard string
	// Offset is where the damaged block starts within the shard, or -1 for a parity shard's footer.
	Offset int64
}

func (e *DamagedShardError) Error() string {
	if e.Offset < 0 {
		return fmt.Sprintf("shard %s has a damaged footer", e.Shard)
	}
	return fmt.Sprintf("shard %s is damaged at offset %d", e.Shard, e.Offset)
}

// FileName returns the name of the data shard's file.
func (s DataShard) FileName() string { return fmt.Sprintf("data-%d-%d", s.Member, s.Index) }

// FileName returns the name of the parity shard's file.
func (s ParityShard) FileName() string { return fmt.Sprintf("parity-%d-%d", s.Group, s.Index) }

// blockReader reads the blocks of an open shard file; reads may run in parallel while nobody changes
// the file.
type blockReader struct {
	file *os.File
	// name is the shard's file name, which errors show.
	name string
	// size is the length of the shard, without the CRC32Cs.
	size int64
}

// blockFile is a shard file that one goroutine at a time appends to.
type blockFile struct {
	blockReader
	// sum is the CRC32C of the last block while that is shorter than blockBytes.
	sum uint32
	// flushed is the file offset before which Flush has nothing to write.
	flushed int64
}

// fileOffset returns where the shard's byte at offset sits in its file.
func fileOffset(offset int64) int64 {
	return offset/blockBytes*(blockBytes+sumBytes) + offset%blockBytes
}

// fileBytes returns the length of a file holding size bytes of a shard.
func fileBytes(size int64) int64 {
	n := fileOffset(size)
	if size%blockBytes != 0 {
		n += sumBytes
	}
	return n
}

// shardBytes returns the length of the shard in a file of n bytes. A last block too short to hold a
// byte and its CRC32C, which a crash can leave, does not count.
func shardBytes(n int64) int64 {
	return n/(blockBytes+sumBytes)*blockBytes + max(n%(blockBytes+sumBytes)-sumBytes, 0)
}

// Size returns the length of the shard.
func (f *blockReader) Size() int64 { return f.size }

// Close closes the file without syncing it.
func (f *blockReader) Close() error { return f.file.Close() }

// ReadAt reads the shard's bytes at off and checks every block it touches. A mismatch is a
// DamagedShardError.
func (f *blockReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("read shard %s failed, offset %d is negative", f.name, off)
	}
	buffer := blockBuffers.Get().(*[blockBytes + sumBytes]byte)
	defer blockBuffers.Put(buffer)
	read := 0
	for read < len(p) {
		if off >= f.size {
			return read, io.EOF
		}

		// Read the whole block that holds off, because its CRC32C covers all of it. A block that p takes goes
		// straight there when p also has room for the CRC32C, which the next block overwrites.
		start := off - off%blockBytes
		length := min(blockBytes, f.size-start)
		block, direct := buffer[:length+sumBytes], start == off && int64(len(p)-read) >= length+sumBytes
		if direct {
			block = p[read:][:length+sumBytes]
		}
		if _, err := f.file.ReadAt(block, fileOffset(start)); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return read, fmt.Errorf("read shard %s at offset %d failed, %w", f.name, start, err)
		}
		if crc32.Checksum(block[:length], castagnoli) != binary.LittleEndian.Uint32(block[length:]) {
			return read, &DamagedShardError{Shard: f.name, Offset: start}
		}
		n := int(length)
		if !direct {
			n = copy(p[read:], block[off-start:length])
		}
		read += n
		off += int64(n)
	}
	return read, nil
}

// Write appends p to the shard, continuing a shorter last block from its recorded CRC32C, so bytes
// damaged since they were written stay detectable. After an error the file may hold part of p, which
// Size does not count.
func (f *blockFile) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		// Write what the last block still takes, then the CRC32C of the block so far behind it.
		inside := f.size % blockBytes
		if inside == 0 {
			f.sum = 0
		}
		part := p[written:min(int64(len(p)), int64(written)+blockBytes-inside)]
		sum, offset := crc32.Update(f.sum, castagnoli, part), fileOffset(f.size)
		f.flushed = min(f.flushed, offset)
		if _, err := f.file.WriteAt(part, offset); err != nil {
			return written, fmt.Errorf("write shard %s at offset %d failed, %w", f.name, f.size, err)
		}
		if _, err := f.file.WriteAt(binary.LittleEndian.AppendUint32(nil, sum), offset+int64(len(part))); err != nil {
			return written, fmt.Errorf("write shard %s at offset %d failed, %w", f.name, f.size, err)
		}
		f.sum = sum
		f.size += int64(len(part))
		written += len(part)
	}
	return written, nil
}

// Flush hands the file range appended since the last Flush to writeback, which writes it to the disk and
// waits for it, so that a disk turn ends with its I/O done. Only Sync makes the file durable.
func (f *blockFile) Flush(writeback func(file *os.File, offset, size int64) error) error {
	end := fileBytes(f.size)
	if end <= f.flushed {
		return nil
	}
	if err := writeback(f.file, f.flushed, end-f.flushed); err != nil {
		return fmt.Errorf("flush shard %s failed, %w", f.name, err)
	}
	f.flushed = end
	return nil
}

// Sync makes the file durable; its directory entry is the caller's.
func (f *blockFile) Sync() error {
	if err := f.file.Sync(); err != nil {
		return fmt.Errorf("sync shard %s failed, %w", f.name, err)
	}
	return nil
}

// DataFile is the open file of one data shard.
type DataFile struct{ blockFile }

// OpenDataFile opens a data shard's file in directory for reading and appending. A missing file is
// created only when create is set; otherwise the error is fs.ErrNotExist.
func OpenDataFile(directory string, shard DataShard, create bool) (*DataFile, error) {
	name, flag := shard.FileName(), os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}
	file, err := os.OpenFile(filepath.Join(directory, name), flag, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open shard %s failed, %w", name, err)
	}
	f := &DataFile{blockFile{blockReader: blockReader{file: file, name: name}}}
	if err := f.load(); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return f, nil
}

// load derives the shard's length and the CRC32C to continue from the file.
func (f *DataFile) load() error {
	info, err := f.file.Stat()
	if err != nil {
		return fmt.Errorf("read the size of shard %s failed, %w", f.name, err)
	}
	f.size = shardBytes(info.Size())
	f.flushed = fileBytes(f.size)
	if f.size%blockBytes == 0 {
		return nil
	}
	var sum [sumBytes]byte
	if _, err := f.file.ReadAt(sum[:], fileOffset(f.size)); err != nil {
		return fmt.Errorf("read shard %s at offset %d failed, %w", f.name, f.size, err)
	}
	f.sum = binary.LittleEndian.Uint32(sum[:])
	return nil
}

// Truncate cuts the shard to length and syncs the file; a shard shorter than length is an error.
//
// A crash can leave bytes beyond the recorded length and overwrite the CRC32C that ended it, so the
// new last block gets the CRC32C of the bytes found, unless the recorded one already matches. Bytes
// below a synced length are never written again, so a crash does not change them.
func (f *DataFile) Truncate(length int64) error {
	if length < 0 || length > f.size {
		return fmt.Errorf("truncate shard %s failed, it holds %d bytes and %d are recorded", f.name, f.size, length)
	}

	// Recompute the CRC32C of a last block that the new length shortens.
	inside := length % blockBytes
	var sum uint32
	if inside != 0 {
		buffer := blockBuffers.Get().(*[blockBytes + sumBytes]byte)
		defer blockBuffers.Put(buffer)
		if _, err := f.file.ReadAt(buffer[:inside], fileOffset(length-inside)); err != nil {
			return fmt.Errorf("read shard %s at offset %d failed, %w", f.name, length-inside, err)
		}
		sum = crc32.Checksum(buffer[:inside], castagnoli)
		if length < f.size || sum != f.sum {
			binary.LittleEndian.PutUint32(buffer[:], sum)
			if _, err := f.file.WriteAt(buffer[:sumBytes], fileOffset(length)); err != nil {
				return fmt.Errorf("write shard %s at offset %d failed, %w", f.name, length, err)
			}
		}
	}

	// Cut the file after the last block, which also drops a torn one.
	if err := f.file.Truncate(fileBytes(length)); err != nil {
		return fmt.Errorf("truncate shard %s failed, %w", f.name, err)
	}
	f.size, f.sum = length, sum
	f.flushed = min(f.flushed, fileBytes(length))
	return f.Sync()
}

// SyncDirectory makes the entries of directory durable: files created, renamed or removed in it.
func SyncDirectory(directory string) error {
	d, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("open directory %s failed, %w", directory, err)
	}
	if err := errors.Join(d.Sync(), d.Close()); err != nil {
		return fmt.Errorf("sync directory %s failed, %w", directory, err)
	}
	return nil
}
