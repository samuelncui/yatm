package media

import (
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"os"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/samuelncui/yatm/internal/transfer"
)

// Compression is one write's frozen Compression choice: Rule decides which files are compressed, none
// when the choice is off, and Stream holds the algorithm, level, workers and frame size. A tar write
// frames its Tape file with them whether or not the choice is off; an LTFS, Volume or Disc write stores
// each file the rule suffixes as a compressed copy. A nil Compression is off.
type Compression struct {
	Rule   compression.Rule
	Stream compression.StreamOptions
}

// enabled reports whether the write compresses files.
func (c *Compression) enabled() bool { return c != nil && c.Rule.Enabled() }

// Suffix returns the suffix of the compressed LTFS, Volume or Disc copy of name and size, or "" when the
// copy is stored as is.
func (c *Compression) Suffix(name string, size int64) string {
	if c == nil || !c.Rule.Suffixed(name, size) {
		return ""
	}
	return compression.Suffix(c.Stream.Algorithm)
}

// FileStream returns the stream options of one compressed copy when concurrency files are written at
// once: the write's workers are shared among them, at least one each, so the write's compression
// stays bounded by its workers.
func (c *Compression) FileStream(concurrency int) compression.StreamOptions {
	stream := c.Stream
	stream.Workers = max(1, stream.Workers/max(1, concurrency))
	return stream
}

// Encoding stores one native LTFS, Volume or Disc target as a compressed copy through the engine's target
// encoder.
type Encoding struct {
	Stream compression.StreamOptions
	// Written, when set, receives the bytes the encoder wrote, once: Settle calls it.
	Written func(int64)
	once    sync.Once
}

// Settle reports the bytes the copy stored to Written. Only the first call does, so the encoder
// closing and an Abandon after it settle the copy once.
func (e *Encoding) Settle(stored int64) {
	if e != nil && e.Written != nil {
		e.once.Do(func() { e.Written(stored) })
	}
}

// Abandon settles the copy as having stored nothing, as a copy does that ended before the engine started
// or closed its encoder. It does nothing once the copy settled.
func (e *Encoding) Abandon() { e.Settle(0) }

// Reservations tracks the compressed copies of one write that reserved the codec's bound and have
// not yet returned what they did not use. A Media that admits files by capacity waits on it when it
// refuses a file, because the bytes the open copies return may make the file fit. The zero value is
// ready to use.
type Reservations struct {
	mu   sync.Mutex
	open int
	idle chan struct{}
}

// Encoding opens one reservation and returns the Encoding of its copy. settle receives the bytes the
// copy stored, once: when its encoder closes, or, for a copy that ended without one, at Abandon with
// zero bytes.
func (r *Reservations) Encoding(stream compression.StreamOptions, settle func(stored int64)) *Encoding {
	r.mu.Lock()
	if r.open == 0 {
		r.idle = make(chan struct{})
	}
	r.open++
	r.mu.Unlock()

	return &Encoding{Stream: stream, Written: func(stored int64) {
		settle(stored)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.open--; r.open == 0 {
			close(r.idle)
		}
	}}
}

// Open reports whether a reservation is still open.
func (r *Reservations) Open() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.open > 0
}

// Wait blocks until every open reservation is settled, ctx ends, or hardStopped closes: the engine drops the
// copies it had not started when it stops hard, and their reservations never settle.
func (r *Reservations) Wait(ctx context.Context, hardStopped <-chan struct{}) error {
	r.mu.Lock()
	idle, open := r.idle, r.open > 0
	r.mu.Unlock()
	if !open {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-hardStopped:
		return errors.New("the transfer engine stopped before the compressed copies settled")
	}
}

// encoder returns the encoding name and the function that compresses one native output.
func (e *Encoding) encoder() (string, func(io.Writer) (io.WriteCloser, error)) {
	return string(e.Stream.Algorithm), func(dst io.Writer) (io.WriteCloser, error) {
		if e.Written == nil {
			return compression.NewStreamWriter(dst, e.Stream), nil
		}
		counted := &countedWriter{dst: dst}
		return &countedStream{StreamWriter: compression.NewStreamWriter(counted, e.Stream), counted: counted, written: e.Settle}, nil
	}
}

// countedWriter counts the bytes written to dst.
type countedWriter struct {
	dst io.Writer
	n   int64
}

func (w *countedWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	w.n += int64(n)
	return n, err
}

// countedStream reports its output's byte count once the stream has written everything.
type countedStream struct {
	*compression.StreamWriter
	counted *countedWriter
	written func(int64)
}

func (s *countedStream) Close() error {
	err := s.StreamWriter.Close()
	s.written(s.counted.n)
	return err
}

// StoredHash hashes the bytes a compressed copy occupies on Media while the engine decodes them. The
// decoding run that owns it is the only writer; read its signature after the run's result.
type StoredHash struct {
	hash     hash.Hash
	size     int64
	complete bool
}

// Signature returns the file signature of the stored bytes once a decode consumed them to the end,
// and nil when none did, as when the engine answered from a cache entry or the copy did not decode.
func (s *StoredHash) Signature() []byte {
	if s == nil || !s.complete {
		return nil
	}
	signature, err := entity.NewFileSignature(s.hash.Sum(nil), s.size)
	if err != nil {
		return nil
	}
	return signature
}

// decode starts one decoding run over src, discarding any earlier run's bytes.
func (s *StoredHash) decode(src io.Reader) io.ReadCloser {
	s.hash, s.size, s.complete = sha256.New(), 0, false
	return &hashedDecode{ReadCloser: compression.NewStreamReader(&hashedStored{Reader: src, owner: s}), owner: s}
}

type hashedStored struct {
	io.Reader
	owner *StoredHash
}

func (h *hashedStored) Read(p []byte) (int, error) {
	n, err := h.Reader.Read(p)
	h.owner.hash.Write(p[:n])
	h.owner.size += int64(n)
	return n, err
}

// hashedDecode marks the stored bytes complete when the decoder ends cleanly, which it does only after
// reading its source to the end.
type hashedDecode struct {
	io.ReadCloser
	owner *StoredHash
}

func (h *hashedDecode) Read(p []byte) (int, error) {
	n, err := h.ReadCloser.Read(p)
	if err == io.EOF {
		h.owner.complete = true
	}
	return n, err
}

// copyDecoder returns the source decoder of a native LTFS, Volume or Disc copy. A copy whose storage
// metadata names a compression algorithm decodes by it, and size is its uncompressed size; a copy
// stored as is has a nil decode. A non-nil stored hashes the stored bytes as the decoder reads them.
func copyDecoder(metadata *entity.StorageMetadata, size int64, stored *StoredHash) (string, func(io.Reader) (io.ReadCloser, error), int64) {
	algorithm := metadata.GetCompression()
	if algorithm == "" {
		return "", nil, 0
	}
	if stored == nil {
		return algorithm, decodeCopy, size
	}
	return algorithm, func(src io.Reader) (io.ReadCloser, error) { return stored.decode(src), nil }, size
}

func decodeCopy(src io.Reader) (io.ReadCloser, error) { return compression.NewStreamReader(src), nil }

// IsDecodeFailure reports a read that failed because a compressed copy's stored bytes did not
// decode: a native copy through the engine's decoder, or a tar member's frames. Neither is an I/O error.
func IsDecodeFailure(err error) bool {
	return errors.Is(err, transfer.ErrEncodedContent) || tarFrameDamage(err)
}

// plaintextInfo reports a compressed copy's plaintext size and keeps its other facts.
type plaintextInfo struct {
	os.FileInfo
	size int64
}

func (i plaintextInfo) Size() int64 { return i.size }

// InspectCopy applies the compressed-copy rule to one ordinary file of an inventory found without
// Library records. The file is compressed exactly when its signature entry describes decoded
// content of a YATM encoding (`zstd` or `lz4`) with a stored size equal to the file's size; its name
// decides nothing, so a renamed copy is still recognized and an original named like a copy is not.
// A replaced file, another encoding or a missing entry means it is stored as is. An entry whose mtime
// is stale still marks the file, since a changed mtime does not change what the file is.
//
// A compressed copy's entry, read at filename, then reports the uncompressed size, names the
// algorithm in its storage metadata and records the file's own size as its stored size; any other
// file's entry is unchanged. A file whose signature entry cannot be read or is malformed has no
// marker to read, so it is taken as is, as every file of a Disc is. The one read of the entry stays on
// entry.Signature for the caller's own use of it.
func InspectCopy(filename string, entry *InventoryEntry) {
	read := &entry.Signature
	read.Entry, read.Status, read.Err = signature.Read(filename)
	marker := read.Entry
	if read.Err != nil || marker.Decoded == nil || marker.Size != entry.Info.Size() {
		return
	}
	algorithm, ok := compression.ParseAlgorithm(marker.Decoded.Encoding)
	if !ok {
		return
	}
	stored := entry.Info.Size()
	var position entity.StoragePosition
	if entry.Storage != nil {
		position.Order = entry.Storage.Order
	}
	position.Metadata = entity.WithCompression(entry.Storage.GetMetadata(), string(algorithm))
	entry.Info, entry.Storage, entry.StoredSize = plaintextInfo{FileInfo: entry.Info, size: marker.Decoded.Size}, &position, &stored
}
