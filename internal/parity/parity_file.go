package parity

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"os"
	"path/filepath"

	"github.com/minio/sha256-simd"
)

// footerBytes is the footer after the last block of a parity shard's file: the payload length, the
// payload's SHA-256, a SHA-256 that names the data the payload was computed from and the CRC32C of all
// three, integers in little-endian order.
const footerBytes = 8 + 2*sha256.Size + sumBytes

// TemporarySuffix ends the name of a parity shard's file until it is complete.
const TemporarySuffix = ".tmp"

// ParityFileWriter writes the file of one parity shard under a temporary name, which Commit replaces
// with the final one, so a file under its final name is complete.
type ParityFileWriter struct {
	blockFile
	path string
	hash hash.Hash
}

// CreateParityFile creates the temporary file of a parity shard in directory, replacing one an
// interrupted computation left.
func CreateParityFile(directory string, shard ParityShard) (*ParityFileWriter, error) {
	path := filepath.Join(directory, shard.FileName())
	file, err := os.OpenFile(path+TemporarySuffix, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create shard %s failed, %w", shard.FileName(), err)
	}
	return &ParityFileWriter{
		blockFile: blockFile{blockReader: blockReader{file: file, name: shard.FileName()}}, path: path, hash: sha256.New(),
	}, nil
}

// Write appends p to the payload.
func (w *ParityFileWriter) Write(p []byte) (int, error) {
	return w.WriteThen(p, func() error { return nil })
}

// WriteThen appends p and runs then, such as its writeback, and hashes p meanwhile, so that the disk does
// not wait for the hash.
func (w *ParityFileWriter) WriteThen(p []byte, then func() error) (int, error) {
	hashed := make(chan struct{})
	go func() {
		defer close(hashed)
		w.hash.Write(p)
	}()
	n, err := w.blockFile.Write(p)
	if err == nil {
		err = then()
	}

	// A file whose write failed is discarded, whatever its hash covers.
	<-hashed
	return n, err
}

// Commit ends the payload with its footer, makes the file durable and gives it its final name,
// replacing an earlier file of the same parity shard. source names the data the payload was computed from.
// A failure leaves the temporary file to Discard.
func (w *ParityFileWriter) Commit(source [sha256.Size]byte) error {
	// The footer covers the payload with its length and SHA-256, itself with a CRC32C.
	footer := binary.LittleEndian.AppendUint64(make([]byte, 0, footerBytes), uint64(w.size))
	footer = append(w.hash.Sum(footer), source[:]...)
	footer = binary.LittleEndian.AppendUint32(footer, crc32.Checksum(footer, castagnoli))
	if _, err := w.file.WriteAt(footer, fileBytes(w.size)); err != nil {
		return fmt.Errorf("write the footer of shard %s failed, %w", w.name, err)
	}

	// The final name appears only once the content is durable.
	if err := w.Sync(); err != nil {
		return err
	}
	if err := w.file.Close(); err != nil {
		return fmt.Errorf("close shard %s failed, %w", w.name, err)
	}
	if err := os.Rename(w.path+TemporarySuffix, w.path); err != nil {
		return fmt.Errorf("complete shard %s failed, %w", w.name, err)
	}
	return SyncDirectory(filepath.Dir(w.path))
}

// Discard closes and removes the temporary file; it does nothing after a Commit.
func (w *ParityFileWriter) Discard() error {
	if err := w.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return fmt.Errorf("close shard %s failed, %w", w.name, err)
	}
	if err := os.Remove(w.path + TemporarySuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove shard %s failed, %w", w.name, err)
	}
	return nil
}

// ParityFile is the open, complete file of one parity shard. Size is the payload length and ReadAt
// reads the payload.
type ParityFile struct {
	blockReader
	sum, source [sha256.Size]byte
}

// OpenParityFile opens a complete parity shard's file in directory and checks its footer.
func OpenParityFile(directory string, shard ParityShard) (*ParityFile, error) {
	name := shard.FileName()
	file, err := os.Open(filepath.Join(directory, name))
	if err != nil {
		return nil, fmt.Errorf("open shard %s failed, %w", name, err)
	}
	f := &ParityFile{blockReader: blockReader{file: file, name: name}}
	if err := f.load(); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return f, nil
}

// load reads the footer, whose payload length must match the file.
func (f *ParityFile) load() error {
	info, err := f.file.Stat()
	if err != nil {
		return fmt.Errorf("read the size of shard %s failed, %w", f.name, err)
	}
	if info.Size() < footerBytes {
		return &DamagedShardError{Shard: f.name, Offset: -1}
	}
	var footer [footerBytes]byte
	if _, err := f.file.ReadAt(footer[:], info.Size()-footerBytes); err != nil {
		return fmt.Errorf("read the footer of shard %s failed, %w", f.name, err)
	}
	const signed = footerBytes - sumBytes
	f.size = shardBytes(info.Size() - footerBytes)
	if crc32.Checksum(footer[:signed], castagnoli) != binary.LittleEndian.Uint32(footer[signed:]) ||
		binary.LittleEndian.Uint64(footer[:]) != uint64(f.size) || fileBytes(f.size) != info.Size()-footerBytes {
		return &DamagedShardError{Shard: f.name, Offset: -1}
	}
	copy(f.sum[:], footer[8:])
	copy(f.source[:], footer[8+sha256.Size:])
	return nil
}

// SHA256 returns the SHA-256 of the payload.
func (f *ParityFile) SHA256() []byte { return f.sum[:] }

// Source returns what the writer of the file gave as the name of the data it was computed from.
func (f *ParityFile) Source() [sha256.Size]byte { return f.source }
