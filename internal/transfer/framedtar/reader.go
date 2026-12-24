package framedtar

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
)

// errEnd reports tar's end-of-archive blocks where a member could start.
var errEnd = errors.New("end of the tar archive")

// DamageError reports a frame of a member that failed to decode or verify. It wraps
// compression.ErrCorrupt.
type DamageError struct {
	// Frame is the damaged frame, counted from the first byte of the reader's source. Its End is zero when
	// the damage hides where the frame ends.
	Frame Extent
	// Content is the part of the file's content the frame holds. It is empty when the frame holds none, or
	// when the member's header could not be read.
	Content Extent
	Err     error
}

func (e *DamageError) Error() string {
	return fmt.Sprintf("tar member frame is damaged, frame=%d-%d content=%d-%d, %v",
		e.Frame.Start, e.Frame.End, e.Content.Start, e.Content.End, e.Err)
}

func (e *DamageError) Unwrap() error { return e.Err }

// MemberReader reads one member and nothing past it. It hands out plaintext before the checksum of the
// frame that holds it, so the header, the content and the trailer are verified only once Read has
// returned io.EOF or Trailer has succeeded. A failure is sticky.
type MemberReader struct {
	stream  *frameStream
	source  *io.LimitedReader // bounds a member of a known stored size; nil inside a Reader
	member  memberStart
	trailer Trailer
	ended   bool // the member was read and verified to its end
	err     error
}

// OpenMember reads the header of the member whose first frame starts src and whose frames take stored
// bytes, the length of its Extent.
//
// Damage is a *DamageError. Frames that end early, or a source that does, wrap compression.ErrTruncated.
// Any other failure that is not the source's own means stored does not match the frames, or that they
// are not a member.
func OpenMember(src io.Reader, stored int64) (*MemberReader, error) {
	source := &io.LimitedReader{R: src, N: stored}
	r := &MemberReader{source: source, stream: newFrameStream(source)}
	member, err := r.stream.begin()
	if err == errEnd {
		return nil, errors.New("tar member extent holds the end of the archive")
	}
	if err != nil {
		return nil, err
	}
	r.member = member
	return r, nil
}

// Reader reads the members of an object in order from its start, whose stored sizes are not known.
type Reader struct {
	stream *frameStream
	member *MemberReader
}

// NewReader returns a Reader of the object that src starts with.
func NewReader(src io.Reader) *Reader { return &Reader{stream: newFrameStream(src)} }

// Next opens the next member, once Trailer has returned the trailer of the one before. It returns io.EOF
// at the end-of-archive blocks, and fails as OpenMember does otherwise; an object cut short ends with
// an error that wraps compression.ErrTruncated.
func (r *Reader) Next() (*MemberReader, error) {
	if r.member != nil && !r.member.ended {
		return nil, errors.New("the previous tar member is not read to its end")
	}
	member, err := r.stream.begin()
	if err == errEnd {
		return nil, io.EOF
	}
	if err != nil {
		return nil, err
	}
	r.member = &MemberReader{stream: r.stream, member: member}
	return r.member, nil
}

// RawFrame returns the frame that holds the content's byte at offset, for a member stored in Raw
// Zstandard frames of frameBytes: the frame's first byte, counted as Extent does from the start of the
// source, and the plaintext bytes in it before that byte.
func (r *MemberReader) RawFrame(offset uint64, frameBytes int) (start, before uint64) {
	plain := r.member.content - r.member.plain + offset
	return r.member.offset + plain/uint64(frameBytes)*compression.RawFrameBytes(frameBytes), plain % uint64(frameBytes)
}

// OpenRange reads length bytes of a member's content that lie behind the first before plaintext bytes of
// src, which starts at a frame, as RawFrame returns both. It returns io.EOF only once every frame it read
// from has been verified, and damage as a MemberReader does.
func OpenRange(src io.Reader, before, length uint64) io.Reader {
	return &rangeReader{stream: newFrameStream(src), before: before, left: length}
}

type rangeReader struct {
	stream *frameStream
	before uint64 // the plaintext offset the range starts at
	left   uint64
	err    error
}

func (r *rangeReader) Read(p []byte) (int, error) {
	if r.err != nil || len(p) == 0 && r.left > 0 {
		return 0, r.err
	}

	// The checksum of the last frame covers what lies behind the range too.
	if r.left == 0 {
		var err error
		if r.stream.data != nil {
			err = r.stream.pass(r.stream.frameEnd())
		}
		if r.err = io.EOF; err != nil {
			r.err = r.stream.failure(err, nil)
		}
		return 0, r.err
	}

	// Only the first call finds plaintext in front of the range.
	n, err := 0, r.stream.pass(r.before)
	if err == nil {
		n, err = r.stream.Read(p[:min(uint64(len(p)), r.left)])
		r.left -= uint64(n)
	}
	if err != nil {
		r.err = r.stream.failure(err, nil)
	}
	return n, r.err
}

// Header returns the member's header facts.
func (r *MemberReader) Header() Header { return r.member.header }

// Read returns the content, exactly the size in the header. It returns io.EOF only after the rest of the
// member passed the checks Trailer makes.
func (r *MemberReader) Read(p []byte) (int, error) {
	// The end of the content leads to the end of the member.
	if r.err != nil {
		return 0, r.err
	}
	left := r.member.contentEnd() - min(r.stream.pos, r.member.contentEnd())
	if left == 0 {
		if _, err := r.Trailer(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}

	// Damage names the frame and the content in it.
	n, err := r.stream.Read(p[:min(uint64(len(p)), left)])
	if err != nil {
		r.err = r.stream.failure(err, &r.member)
	}
	return n, r.err
}

// Trailer returns the trailer of a member whose content was read whole. It verifies the padding, the
// trailer and the last frame and requires the frames to end exactly at the stored size.
func (r *MemberReader) Trailer() (Trailer, error) {
	if r.ended || r.err != nil {
		return r.trailer, r.err
	}
	if r.stream.pos < r.member.contentEnd() {
		return Trailer{}, errors.New("tar member content is not read whole")
	}
	trailer, err := r.finish()
	if err != nil {
		r.err = r.stream.failure(err, &r.member)
		return Trailer{}, r.err
	}
	r.trailer, r.ended = trailer, true
	return trailer, nil
}

// finish reads what follows the content.
func (r *MemberReader) finish() (Trailer, error) {
	padding := make([]byte, r.member.end()-r.stream.pos)
	if err := r.stream.full(padding); err != nil {
		return Trailer{}, err
	}
	if !zeroBytes(padding) {
		return Trailer{}, errors.New("tar member padding is not zero")
	}
	trailer, err := r.stream.trailer(&r.member)
	if err != nil {
		return Trailer{}, err
	}
	if r.source != nil && r.source.N != 0 {
		return Trailer{}, fmt.Errorf("tar member ends %d bytes before its stored size", r.source.N)
	}
	return trailer, nil
}

// memberStart is what a member's header settles about the plaintext after it.
type memberStart struct {
	header  Header
	offset  uint64 // the first frame's physical offset
	plain   uint64 // the plaintext offset of the first frame
	content uint64 // the plaintext offset of the content
}

// contentEnd returns the plaintext offset where the content ends.
func (m *memberStart) contentEnd() uint64 { return m.content + uint64(m.header.Info.Size()) }

// end returns the plaintext offset where the content's padding ends and the trailer starts.
func (m *memberStart) end() uint64 { return m.content + paddedBytes(m.header.Info.Size()) }

// frameStream reads the plaintext of consecutive frames. Once a frame's plaintext is consumed it reads
// the frame to its end, which verifies it, so that it then stands between frames.
type frameStream struct {
	frames  *compression.FrameReader
	frame   compression.FrameInfo // the last data frame reached
	data    io.Reader             // the open frame's plaintext; nil between frames
	pos     uint64                // plaintext offset
	scratch []byte                // plaintext that pass discards
}

func newFrameStream(src io.Reader) *frameStream {
	return &frameStream{frames: compression.NewFrameReader(src)}
}

// frameEnd returns the plaintext offset where the last data frame reached ends.
func (s *frameStream) frameEnd() uint64 { return s.frame.PlainOffset + s.frame.ContentSize }

// Read returns plaintext of one frame, with the failure of the frame when p takes its last bytes. The
// source ending between frames is truncation, since a reader asks only for plaintext it needs.
func (s *frameStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.data == nil {
		if err := s.open(); err != nil {
			return 0, err
		}
	}

	// Stop at the frame's end, and verify the frame as soon as its plaintext is consumed.
	n, err := s.data.Read(p[:min(uint64(len(p)), s.frameEnd()-s.pos)])
	s.pos += uint64(n)
	if err == nil && s.pos == s.frameEnd() {
		err = s.verify()
	}
	if err == io.EOF {
		s.data, err = nil, nil
	}
	return n, err
}

// verify reads the open frame, whose plaintext is consumed, to its end, which io.EOF reports.
func (s *frameStream) verify() error {
	var extra [1]byte
	for {
		n, err := s.data.Read(extra[:])
		if n != 0 {
			return &compression.FrameError{Frame: s.frame,
				Err: fmt.Errorf("frame at offset %d holds more than its content size, %w", s.frame.Offset, compression.ErrCorrupt)}
		}
		if err != nil {
			return err
		}
	}
}

// full fills p. Unlike io.ReadFull it keeps the failure of a frame whose last byte fills p.
func (s *frameStream) full(p []byte) error {
	for len(p) > 0 {
		n, err := s.Read(p)
		if err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// next moves to the next frame that holds plaintext; io.EOF reports the clean end of the source.
func (s *frameStream) next() error {
	for {
		info, err := s.frames.Next()
		if err != nil {
			return err
		}
		if !info.Skippable && info.ContentSize != 0 {
			s.frame = info
			return nil
		}
	}
}

// open opens the next frame that holds plaintext.
func (s *frameStream) open() error {
	if err := s.next(); err != nil {
		return cut(err)
	}
	return s.start()
}

// start opens the frame next moved to.
func (s *frameStream) start() error {
	data, err := s.frames.Plaintext()
	if err != nil {
		return err
	}
	s.data = data
	return nil
}

// pass moves to a plaintext offset. It decodes the rest of the open frame and the frame that offset lies
// inside, and passes over the frames between without decoding them.
func (s *frameStream) pass(target uint64) error {
	for s.pos < target {
		if s.data != nil {
			if s.scratch == nil {
				s.scratch = make([]byte, 64<<10)
			}
			if _, err := s.Read(s.scratch[:min(uint64(len(s.scratch)), target-s.pos)]); err != nil {
				return err
			}
			continue
		}

		// Between frames, the next frame's header tells whether target lies beyond it.
		if err := s.next(); err != nil {
			return cut(err)
		}
		if s.frameEnd() > target {
			if err := s.start(); err != nil {
				return err
			}
			continue
		}
		if _, err := s.frames.Skip(); err != nil {
			return err
		}
		s.pos = s.frameEnd()
	}
	return nil
}

// begin reads the header of the member that starts at the next frame; errEnd reports the end-of-archive
// blocks.
func (s *frameStream) begin() (memberStart, error) {
	if err := s.open(); err != nil {
		return memberStart{}, s.failure(err, nil)
	}
	offset, plain := s.frame.Offset, s.frame.PlainOffset
	header, err := s.header()
	if err == errEnd {
		return memberStart{}, err
	}
	if err != nil {
		return memberStart{}, s.failure(err, nil)
	}
	return memberStart{header: header, offset: offset, plain: plain, content: s.pos}, nil
}

// trailer reads the trailer that follows a member's padding, passing over global headers of other
// programs, and requires it to end the member's last frame.
func (s *frameStream) trailer(member *memberStart) (Trailer, error) {
	for {
		trailer, found, err := s.globalHeader()
		if err != nil {
			return Trailer{}, err
		}
		if !found {
			continue
		}
		if s.data != nil {
			return Trailer{}, errors.New("a frame holds data after its member's trailer")
		}
		info := member.header.Info
		if trailer.Signature.Size != info.Size() || trailer.Signature.MtimeNS != info.ModTime().UnixNano() {
			return Trailer{}, errors.New("tar trailer describes another file than its member's header")
		}
		return trailer, nil
	}
}

// failure turns damage to a frame into a DamageError and returns any other err as it is. It passes over
// the damaged frame when the frame's end can be found, so that reading can go on after it. member is nil
// while the header is unread.
func (s *frameStream) failure(err error, member *memberStart) error {
	// Plaintext that does not parse may come from a damaged frame, which only the frame's end shows.
	if s.data != nil {
		if frameErr := s.pass(s.frameEnd()); frameErr != nil {
			err = frameErr
		}
	}
	var damaged *compression.FrameError
	if !errors.Is(err, compression.ErrCorrupt) || !errors.As(err, &damaged) {
		return err
	}
	failure := &DamageError{Frame: Extent{Start: damaged.Frame.Offset}, Err: err}

	// The file's content in the frame is what lies between the header and the padding.
	start, end := damaged.Frame.PlainOffset, damaged.Frame.PlainOffset+damaged.Frame.ContentSize
	if member != nil {
		start, end = max(start, member.content), min(end, member.contentEnd())
		if start < end {
			failure.Content = Extent{Start: start - member.content, End: end - member.content}
		}
	}

	// Only a frame whose block structure is intact has a known end.
	if _, err := s.frames.SkipDamaged(); err != nil {
		return failure
	}
	failure.Frame.End = s.frames.Offset()
	s.data, s.pos = nil, s.frameEnd()
	return failure
}

// cut turns the end of the source where the archive needs more into truncation.
func cut(err error) error {
	if err == io.EOF {
		return fmt.Errorf("framed tar ends inside its archive, %w", compression.ErrTruncated)
	}
	return err
}

// header reads a member's header chain. errEnd reports the end-of-archive blocks.
func (s *frameStream) header() (Header, error) {
	// Bound the chain before allocating for it; archive/tar checks and decodes what it holds.
	var chain bytes.Buffer
	for {
		var block [blockBytes]byte
		if err := s.full(block[:]); err != nil {
			return Header{}, err
		}
		if zeroBytes(block[:]) {
			if chain.Len() != 0 {
				return Header{}, errors.New("tar extended header has no member")
			}
			if err := s.full(block[:]); err != nil {
				return Header{}, err
			}
			if !zeroBytes(block[:]) {
				return Header{}, errors.New("tar end-of-archive second block is not zero")
			}
			return Header{}, errEnd
		}
		chain.Write(block[:])
		kind := block[156]
		if kind == tar.TypeReg || kind == tar.TypeRegA {
			break
		}
		if kind != tar.TypeXHeader {
			return Header{}, fmt.Errorf("unsupported tar member type, type=%q", kind)
		}
		if err := s.extension(&chain, block[:], maxHeaderBytes-blockBytes); err != nil {
			return Header{}, err
		}
	}
	h, err := tar.NewReader(&chain).Next()
	if err != nil {
		return Header{}, fmt.Errorf("parse tar header failed, %w", err)
	}

	// Accept only what a Writer emits: a regular file with a relative path and raw xattrs.
	if h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > math.MaxInt64-(blockBytes-1) {
		return Header{}, fmt.Errorf("unsupported tar member type or size, type=%q size=%d", h.Typeflag, h.Size)
	}
	if err := entity.ValidateRelativePath(h.Name); err != nil {
		return Header{}, fmt.Errorf("unsupported tar member path, %w", err)
	}
	xattrs := make(map[string][]byte)
	for key, value := range h.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return Header{}, errors.New("tar sparse extensions are unsupported")
		}
		name, ok := strings.CutPrefix(key, xattrRecord)
		if !ok {
			continue
		}
		if err := checkXattrName(name); err != nil {
			return Header{}, err
		}
		xattrs[name] = []byte(value)
	}
	return Header{Name: h.Name, Info: h.FileInfo(), Xattrs: xattrs}, nil
}

// globalHeader reads one global header. found is false for one that holds no signature.
func (s *frameStream) globalHeader() (trailer Trailer, found bool, err error) {
	// The header block and its payload.
	var chain bytes.Buffer
	var block [blockBytes]byte
	if err := s.full(block[:]); err != nil {
		return Trailer{}, false, err
	}
	if kind := block[156]; kind != tar.TypeXGlobalHeader {
		return Trailer{}, false, fmt.Errorf("tar member has no trailer, type=%q", kind)
	}
	chain.Write(block[:])
	if err := s.extension(&chain, block[:], maxHeaderBytes); err != nil {
		return Trailer{}, false, err
	}

	// The standard reader returns a global header with its records.
	h, err := tar.NewReader(&chain).Next()
	if err != nil {
		return Trailer{}, false, fmt.Errorf("parse tar trailer failed, %w", err)
	}
	return parseTrailer(h.PAXRecords[commentRecord])
}

// extension appends the padded payload of an extended or global header to chain, which stays within
// limit.
func (s *frameStream) extension(chain *bytes.Buffer, block []byte, limit int) error {
	// The size is checked before it allocates.
	field := block[124:136]
	if field[0]&0x80 != 0 {
		return errors.New("unsupported tar extension size encoding")
	}
	size, err := strconv.ParseUint(strings.Trim(string(field), " \x00"), 8, 32)
	if err != nil {
		return fmt.Errorf("parse tar extension size failed, %w", err)
	}
	padded := int(paddedBytes(int64(size)))
	if chain.Len()+padded > limit {
		return fmt.Errorf("tar headers exceed the %d-byte metadata limit", maxHeaderBytes)
	}

	// The payload and its padding.
	payload := make([]byte, padded)
	if err := s.full(payload); err != nil {
		return err
	}
	if !zeroBytes(payload[size:]) {
		return errors.New("tar extension padding is not zero")
	}
	chain.Write(payload)
	return nil
}

func zeroBytes(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}
