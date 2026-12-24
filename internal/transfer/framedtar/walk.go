package framedtar

import (
	"errors"
	"hash"
	"io"
	"sync"

	"github.com/minio/sha256-simd"
	"github.com/samuelncui/yatm/internal/compression"
)

// WalkedMember is one complete member that Walk found.
type WalkedMember struct {
	Header Header
	// Extent is where the member's frames lie, counted from the first byte of the walk.
	Extent Extent
	// Compression is the algorithm that compressed the member; it is empty for a member its frames did not
	// shrink, as one stored Raw.
	Compression compression.Algorithm
	Trailer     Trailer
	// SHA256 is the hash of the content, set when the walk was asked to read the content and every frame
	// of the member verified.
	SHA256 []byte
	// Damage is the first damaged frame among those the walk decoded, nil when it found none. The frame
	// that holds the header leaves Header unverified, and the one that holds the trailer leaves Trailer
	// empty.
	Damage *DamageError
}

// Walk reads an object from its start and calls emit for each complete member in order, voided ones
// included. complete reports that it reached the end-of-archive blocks; an object cut short ends the
// walk without an error, and the member it cuts is not emitted.
//
// The walk decodes each member's first frame, which holds its header, and its frames from the end of the
// content on, which hold its trailer. With content it decodes the frames between too, hashes the content
// and reports each number of bytes of it that it read; without, it passes over them undecoded. Damage to
// them is in no member's Damage: a member that has such a frame has no SHA256, and a read of it finds the
// damage. A damaged frame ends the walk with a *DamageError only when it hides a member's header or where a
// member ends.
func Walk(src io.Reader, content func(read int), emit func(*WalkedMember) error) (complete bool, err error) {
	s := newFrameStream(src)
	for {
		member, err := s.walkMember(content)
		switch {
		case err == errEnd:
			return true, s.walkEnd()
		case errors.Is(err, compression.ErrTruncated) && !errors.Is(err, compression.ErrCorrupt):
			return false, nil
		case err != nil:
			return false, err
		}
		if err := emit(member); err != nil {
			return false, err
		}
	}
}

// walkMember reads the next member's facts.
func (s *frameStream) walkMember(content func(read int)) (*WalkedMember, error) {
	start, err := s.begin()
	if err != nil {
		return nil, err
	}
	member := &WalkedMember{Header: start.header, Extent: Extent{Start: start.offset}}
	format := s.frame.Algorithm
	// A failure to read the content is handled below, as one of a walk that passes over it.
	if content != nil {
		member.SHA256, err = s.hashContent(&start, content)
	}
	for {
		// The rest of the header's frame verifies the header; the trailer follows the content.
		if err == nil {
			err = s.pass(start.end())
		}
		if err == nil {
			member.Trailer, err = s.trailer(&start)
		}
		if err == nil {
			break
		}

		// Damage ends the walk unless the frame's end is known. A second failure after damage may follow
		// from a header that the first one falsified, so it is reported with it.
		var damage *DamageError
		if !errors.As(s.failure(err, &start), &damage) || damage.Frame.End == 0 {
			if damage != nil {
				err = damage
			}
			if member.Damage != nil {
				err = errors.Join(member.Damage, err)
			}
			return nil, err
		}
		// The header's frame and one that reaches past the content are decoded by every walk. Damage to a
		// frame between them is for the content's reader to find.
		err = nil
		if s.frame.PlainOffset >= start.content && s.frameEnd() <= start.end() {
			continue
		}
		if member.Damage == nil {
			member.Damage = damage
		}
		if s.pos < start.end() {
			continue
		}

		// The damaged frame held the trailer, or its start; the size a Writer gives every trailer tells
		// where the member ends.
		end := start.end() + trailerBytes
		if err := s.pass(end); err != nil {
			return nil, errors.Join(member.Damage, err)
		}
		if s.pos != end || s.data != nil {
			return nil, member.Damage
		}
		break
	}
	if member.Damage != nil {
		member.SHA256 = nil
	}
	member.Extent.End = s.frames.Offset()
	member.Compression = compressedBy(format, member.Extent, s.pos-start.plain)
	return member, nil
}

// walkEnd requires that only skippable frames follow the end-of-archive blocks. An object cut inside
// them lost nothing.
func (s *frameStream) walkEnd() error {
	if s.data != nil {
		return errors.New("a frame holds data after the tar end-of-archive blocks")
	}
	switch err := s.next(); {
	case err == nil:
		return errors.New("frames follow the tar end-of-archive blocks")
	case err != io.EOF && !errors.Is(err, compression.ErrTruncated):
		return err
	}
	return nil
}

// contentChunks keeps the buffers that carry content to its hash.
var contentChunks = sync.Pool{New: func() any { return new([contentChunkBytes]byte) }}

const (
	contentChunkBytes = 1 << 20
	// contentChunkQueue bounds the chunks that wait for the hash.
	contentChunkQueue = 4
)

// hashContent reads a member's content and padding and returns the content's SHA-256, or nil when the
// padding is not zero, which a read of the member reports.
func (s *frameStream) hashContent(member *memberStart, content func(read int)) ([]byte, error) {
	// Content that fits one chunk is hashed where it is; the hash of more runs beside the read, so that
	// it does not hold up the source.
	sum := sha256.New()
	chunk := contentChunks.Get().(*[contentChunkBytes]byte)
	defer contentChunks.Put(chunk)
	if size := member.contentEnd() - s.pos; size <= contentChunkBytes {
		if err := s.full(chunk[:size]); err != nil {
			return nil, err
		}
		sum.Write(chunk[:size])
		content(int(size))
	} else if err := s.hashBeside(sum, member.contentEnd(), content); err != nil {
		return nil, err
	}

	padding := chunk[:member.end()-s.pos]
	if err := s.full(padding); err != nil {
		return nil, err
	}
	if !zeroBytes(padding) {
		return nil, nil
	}
	return sum.Sum(nil), nil
}

// hashBeside reads up to the plaintext offset end while another goroutine writes what was read into sum.
// It returns once sum has all of it.
func (s *frameStream) hashBeside(sum hash.Hash, end uint64, content func(read int)) error {
	read, done := make(chan []byte, contentChunkQueue), make(chan struct{})
	go func() {
		defer close(done)
		for part := range read {
			sum.Write(part)
			contentChunks.Put((*[contentChunkBytes]byte)(part[:contentChunkBytes]))
		}
	}()
	defer func() {
		close(read)
		<-done
	}()

	for s.pos < end {
		chunk := contentChunks.Get().(*[contentChunkBytes]byte)
		part := chunk[:min(contentChunkBytes, end-s.pos)]
		if err := s.full(part); err != nil {
			contentChunks.Put(chunk)
			return err
		}
		content(len(part))
		read <- part
	}
	return nil
}
