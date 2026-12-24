package framedtar

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio/signature"
)

// errEnded reports a call on a member after Finish or Void.
var errEnded = errors.New("tar member has ended")

// Writer writes one object. Frames are encoded in parallel and written to the destination by one
// goroutine, in order, with the bounded buffers of compression.StreamWriter.
//
// All methods, and those of its Members except Extent, must be called from one goroutine, and Close or
// Abort must be called to stop the internal goroutines. A destination failure is sticky: later calls
// return it and nothing more is written.
type Writer struct {
	codec   *compression.StreamWriter
	options Options
	active  *Member // the member between Open and Finish or Void
}

// NewWriter starts an object in dst, whose first byte is offset zero of every Extent, with options that
// Check accepts.
func NewWriter(dst io.Writer, options Options) *Writer {
	return &Writer{codec: compression.NewStreamWriter(dst, options.stream()), options: options}
}

// Open starts the member of one file, which must be finished or voided before the next. An error that
// wraps ErrHeader refuses only this member. written, unless nil, receives the member's extent once its
// last frame is written; it runs on the output goroutine, must return promptly and must not call the
// Writer or its Members.
func (w *Writer) Open(header Header, written func(Extent)) (*Member, error) {
	// A refusal comes before the first byte.
	if w.active != nil {
		return nil, errors.New("the previous tar member is still open")
	}
	encoded, err := encodeHeader(header)
	if err != nil {
		return nil, err
	}

	// The header chain opens the member's frames, and the content continues in them. What is not
	// compressed goes to Raw frames, whose sizes the member's size settles now.
	m := &Member{writer: w, entry: signature.Entry{Size: header.Info.Size(), MtimeNS: header.Info.ModTime().UnixNano()},
		left: header.Info.Size(), plain: plainBytes(encoded, header), written: written, done: make(chan struct{})}
	var raw uint64
	if !w.options.Rule.Content(header.Name, header.Info.Size()) {
		raw = m.plain
	}
	if err := w.codec.Raw(raw); err != nil {
		return nil, err
	}
	if err := w.codec.Mark(func(offset uint64) { m.extent.Start = offset }); err != nil {
		return nil, err
	}
	if _, err := w.codec.Write(encoded); err != nil {
		return nil, err
	}
	w.active = m
	return m, nil
}

// Close writes the end-of-archive blocks in a frame of their own and returns once every frame is
// written. Closing inside a member aborts the object.
func (w *Writer) Close() error {
	if w.active != nil {
		w.codec.Abort()
		return errors.New("framed tar closed inside a member")
	}

	// A failure is sticky, so the codec's Close returns it.
	if err := w.codec.Raw(0); err == nil {
		_, _ = w.codec.Write(make([]byte, endBytes))
	}
	return w.codec.Close()
}

// Abort stops the object without writing the frames not yet written.
func (w *Writer) Abort() { w.codec.Abort() }

// Member is one file being written.
type Member struct {
	writer  *Writer
	entry   signature.Entry // the file's facts, without its hash
	left    int64           // content bytes still missing
	plain   uint64          // the bytes of tar the member holds
	written func(Extent)
	extent  Extent
	done    chan struct{} // closed once extent is final
}

// Write adds content, which it copies. It refuses, whole, a write that exceeds the size in the header.
func (m *Member) Write(p []byte) (int, error) {
	if err := m.takes(p); err != nil {
		return 0, err
	}
	n, err := m.writer.codec.Write(p)
	m.left -= int64(n)
	return n, err
}

// WriteOwned adds content like Write, but the content stays unchanged until the Writer calls release, once
// and from any goroutine, also when it fails.
func (m *Member) WriteOwned(p []byte, release func()) error {
	if err := m.takes(p); err != nil {
		release()
		return err
	}
	if err := m.writer.codec.WriteOwned(p, release); err != nil {
		return err
	}
	m.left -= int64(len(p))
	return nil
}

// takes returns why the member cannot take p as its next content.
func (m *Member) takes(p []byte) error {
	switch {
	case m.writer.active != m:
		return errEnded
	case int64(len(p)) > m.left:
		return fmt.Errorf("tar member content exceeds its size by %d bytes, %w", int64(len(p))-m.left, tar.ErrWriteTooLong)
	}
	return nil
}

// Finish ends a member whose content is complete with a trailer that holds the content's SHA-256; an
// empty hash is recorded as unknown. A refused hash or missing content leaves the member open, to be
// voided. The member's extent is final once its last frame is written.
func (m *Member) Finish(sha256 []byte) error {
	if m.writer.active != m {
		return errEnded
	}
	if m.left != 0 {
		return fmt.Errorf("tar member content is short of its size, missing=%d, %w", m.left, io.ErrUnexpectedEOF)
	}
	entry := m.entry
	entry.SHA256 = sha256
	return m.end(Trailer{Signature: entry})
}

// Void ends a member whose source failed: zeros stand for the missing content and the trailer has the
// void flag and no hash. The object takes further members.
func (m *Member) Void() error {
	if m.writer.active != m {
		return errEnded
	}

	// A Raw frame keeps the size it declared; the zeros behind it are compressed.
	codec := m.writer.codec
	if err := m.zeros(min(m.left, int64(codec.RawFrameLeft()))); err != nil {
		return err
	}
	if m.left > 0 {
		if err := codec.Raw(0); err != nil {
			return err
		}
		if err := m.zeros(m.left); err != nil {
			return err
		}
	}
	return m.end(Trailer{Signature: m.entry, Void: true})
}

// zeros adds n zeros of content.
func (m *Member) zeros(n int64) error {
	zeros := make([]byte, min(n, 1<<20))
	for n > 0 {
		part := zeros[:min(n, int64(len(zeros)))]
		if err := m.WriteOwned(part, func() {}); err != nil {
			return err
		}
		n -= int64(len(part))
	}
	return nil
}

// end writes the content's block padding and the trailer, then ends the member's last frame.
func (m *Member) end(trailer Trailer) error {
	// A refused trailer comes before the padding.
	encoded, err := encodeTrailer(trailer)
	if err != nil {
		return err
	}
	codec, size := m.writer.codec, m.entry.Size
	if _, err := codec.Write(make([]byte, paddedBytes(size)-uint64(size))); err != nil {
		return err
	}
	if _, err := codec.Write(encoded); err != nil {
		return err
	}

	// The mark runs after the last frame is written.
	if err := codec.Mark(m.ended); err != nil {
		return err
	}
	m.writer.active = nil
	return nil
}

// ended records the end of the member's last frame, on the output goroutine.
func (m *Member) ended(offset uint64) {
	m.extent.End = offset
	if m.written != nil {
		m.written(m.extent)
	}
	close(m.done)
}

// Extent returns where the member's frames lie in the object, from its first frame's start to its last
// frame's end. After Finish or Void it waits for the last frame; it reports false when the object
// stopped before that frame was written.
func (m *Member) Extent() (Extent, bool) {
	select {
	case <-m.done:
	case <-m.writer.codec.Done():
	}

	// No mark runs once the codec is done, so a member that is not done by now never is.
	select {
	case <-m.done:
		return m.extent, true
	default:
		return Extent{}, false
	}
}

// Compression returns the algorithm that compressed a member whose extent is final, as WalkedMember
// reports it; it is empty for a member its frames did not shrink, as one stored Raw.
func (m *Member) Compression() compression.Algorithm {
	return compressedBy(m.writer.options.stream().Algorithm, m.extent, m.plain)
}
