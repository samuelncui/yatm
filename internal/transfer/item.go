package transfer

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"time"

	"github.com/samuelncui/yatm/internal/usertext"
)

// Item is one unit of work owned by the caller.
//
// The caller implements Item over whatever state it owns, so the item is the handle that ties a
// result back to that state: Result.Job is the exact instance that was submitted, and no id
// lookup or payload plumbing is needed. The engine calls Source and Targets once each, under panic
// protection, while describing the item, and never keeps the item afterwards.
type Item interface {
	// Source returns the exact native path to read, or the content source display identifier.
	Source() string

	// Targets returns native paths or content target display identifiers. An empty slice writes nothing: the source is
	// read and hashed only when the hash policy produces a hash, so the default HashOff reports
	// neither a copy nor a hash.
	Targets() []string
}

// ContentMetadata is an immutable snapshot observed when a source opens. Endpoint implementations
// retain ownership of their input; the engine copies the snapshot before forwarding it to targets.
type ContentMetadata struct {
	Info   fs.FileInfo
	Xattrs map[string][]byte
}

// ContentSource opens one member in an ordered content stream. The engine observes Stat and optional
// Xattrs once before opening targets. It owns any returned file, even alongside an error, and
// closes it once before another member opens or its native outputs can be committed.
type ContentSource interface {
	Open(context.Context) (fs.File, error)
}

// XattrReader optionally supplies ordinary attributes from an opened content source. Values are
// opaque bytes. Providers normalize missing or unsupported attribute facilities to an empty map.
type XattrReader interface {
	Xattrs() (map[string][]byte, error)
}

// ContentTarget opens one member using observed source metadata. Its matching target string is
// a display identifier, never a filesystem path.
type ContentTarget interface {
	Open(context.Context, ContentMetadata) (ContentWriter, error)
}

// ContentWriter receives member bytes. The engine calls Finish exactly once after writes stop and the
// content is hashed, passing the SHA-256 of the bytes it read, nil when the hash policy produced none or
// the read failed, and the transfer failure, if any; Finish must not publish a truncated member as
// successful.
type ContentWriter interface {
	// WriteOwned appends p, which stays unchanged until the writer calls release, once and from any goroutine,
	// also when it fails. A writer that holds p back needs no copy of it.
	WriteOwned(p []byte, release func()) error
	Finish(sha256 []byte, cause error) error
}

// ErrSourceRead identifies a failure of an item's source while its transfer runs: opening or
// observing a content source, reading or decoding a source, a content size mismatch, or closing
// the source. The engine wraps it wherever it reports that failure, in Result.Err or inside a
// TargetResult.Err, so a caller can tell a source failure from a target's own failure.
var ErrSourceRead = errors.New("read source failed")

// ErrMemberSettled marks an endpoint failure that ends only its own member. A content source that
// wraps it in an Open, Read or Close error, a content target that wraps it in an Open error and
// returns no writer, or a content writer that wraps it in its own Finish error has left its ordered
// stream at a usable boundary: that member fails, but later members are still admitted instead of
// the endpoint failure stopping the run. A writer settles only with a marker it adds itself: one it
// merely passes on from the cause Finish received, by returning, wrapping or joining that cause,
// does not count. A refused content target fails alone; the item's other
// targets continue. A content writer's own Write error always stops the run.
var ErrMemberSettled = errors.New("transfer: endpoint member failure is settled")

// ContentSourceItem optionally supplies a stream source. A nil source selects the native Source
// path. A content source requires LinearDevice(true) on the source side and buffered reads.
type ContentSourceItem interface {
	ContentSource() ContentSource
}

// ContentTargetItem optionally supplies stream targets. ContentTargets is either nil or aligned
// with Targets; nil entries select native target paths. A content target requires
// LinearDevice(true) on the target side, and at most one is supported per item. Native sides
// retain their device options.
type ContentTargetItem interface {
	ContentTargets() []ContentTarget
}

// ReadModeItem optionally selects how one item's source content is read. Items that do not
// implement it use the source device mode set by WithReadMode, which defaults to ReadBuffered.
// The engine calls ReadMode once while indexing a describable item. A panic or invalid mode fails only
// that item; it does not stop the run.
type ReadModeItem interface {
	ReadMode() ReadMode
}

// TargetEncoderItem optionally encodes every native target of one item. The engine calls
// TargetEncoder once while indexing; a nil encode writes plaintext, and a non-nil one requires a
// non-empty encoding name of at most 64 bytes. For each native output the engine
// calls the encoder with that output's file writer, writes the item's plaintext into the returned
// writer and closes it once after the last write. Close flushes the encoded tail into dst and
// returns only after every write into dst has finished. An encoded target is never preallocated
// and receives a managed signature entry that marks the file as encoded and names the encoding,
// so a failure to write it fails that target. While the transfer computes hashes the entry holds
// both the plaintext hash and the hash of the stored bytes. Content targets are not encoded.
type TargetEncoderItem interface {
	TargetEncoder() (encoding string, encode func(dst io.Writer) (io.WriteCloser, error))
}

// ErrEncodedContent identifies a native source whose item decoder failed: an error from the
// decoder function or its reader, or plaintext that differs from the declared size. The native
// source's own read errors keep their identity instead.
var ErrEncodedContent = usertext.With(errors.New("transfer: encoded content cannot be decoded"), "YATM cannot decompress this copy. Use another copy of the file.")

// SourceDecoderItem optionally decodes one item's native source. The engine calls SourceDecoder once
// while indexing; a nil decode reads plaintext, and a non-nil one requires a non-empty encoding
// name of at most 64 bytes. size is the plaintext size: it replaces the
// stored file's size in results, progress, read-ahead and target allocation, and the decoded
// bytes must match it. When the source starts reading, the engine calls decode with the opened native
// reader and reads plaintext from the returned reader until io.EOF; it closes that reader once
// before the native descriptor. A decoded source reuses and refreshes only the decoded part of
// the managed signature entry, for its encoding and size, and requires native targets.
type SourceDecoderItem interface {
	SourceDecoder() (encoding string, decode func(src io.Reader) (io.ReadCloser, error), size int64)
}

// SimpleJob is an Item that carries no state of its own: Path is the source and Dsts are the
// destinations. A caller that submits a SimpleJob finds its result by matching Result.Job
// against the pointer it submitted, because SimpleJob has no callback of its own.
type SimpleJob struct {
	Path string
	Dsts []string
}

// Source returns the path to read.
func (j *SimpleJob) Source() string { return j.Path }

// Targets returns the destinations; an empty slice reads without writing, and it produces a
// hash only when the run's hash policy does.
func (j *SimpleJob) Targets() []string { return j.Dsts }

// Result reports the content facts of one finished item, one outcome per requested target, and
// the item's own error.
//
// A result that carries an error is delivered as soon as it is produced; results without an
// error are buffered. Result order is unspecified: results arrive in completion order, and a
// failure may therefore arrive before a success of the same submission batch. A linear target
// still writes in request order, because one writer consumes items in that order.
type Result struct {
	// Job is the exact Item instance that was submitted.
	Job Item

	// Err is the item-level error. A nil Err means the item completed, even when every
	// requested target failed: an item that could not be processed at all is what fails,
	// and its target outcomes are still reported.
	Err error

	// Size, Mode and ModTime describe the source facts the item observed, and WriteTime is
	// when its copy stage started. A decoded source reports its declared plaintext Size.
	Size      int64
	Mode      fs.FileMode
	ModTime   time.Time
	WriteTime time.Time

	// SHA256 is the hash of the bytes actually read; it is nil when the hash policy produces
	// no hash. SignatureCacheHit reports that a stored hash was reused instead of computed.
	SHA256            []byte
	SignatureCacheHit bool

	// Targets holds one outcome per requested target, in request order. A target that was
	// not written still has an outcome.
	Targets []TargetResult
}

// TargetResult is the outcome of one requested target.
type TargetResult struct {
	Path string
	// StoredSize counts the bytes the engine wrote to a written native target: Result.Size, or the encoded
	// size when the item encodes its targets. It is zero for a failed or content target.
	StoredSize int64
	// StoredSHA256 is the SHA-256 of the stored bytes of a written native target whenever the
	// transfer hashes its content; for a plaintext target it equals Result.SHA256. It is nil only
	// when unknown: the hash policy produced no hash, or the target is a content target or failed.
	StoredSHA256 []byte

	// Err is nil when the target was written. Target failures keep their error identity, so
	// errors.Is(err, ErrTargetNoSpace) identifies an exhausted medium.
	Err error
}
