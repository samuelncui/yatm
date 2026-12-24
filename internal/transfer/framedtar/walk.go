package framedtar

import (
	"errors"
	"io"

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
// content on, which hold its trailer. It passes over the frames between undecoded, so damage there goes
// unseen. A damaged frame ends the walk with a *DamageError only when it hides a member's header or where
// a member ends.
func Walk(src io.Reader, emit func(*WalkedMember) error) (complete bool, err error) {
	s := newFrameStream(src)
	for {
		member, err := s.walkMember()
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
func (s *frameStream) walkMember() (*WalkedMember, error) {
	start, err := s.begin()
	if err != nil {
		return nil, err
	}
	member := &WalkedMember{Header: start.header, Extent: Extent{Start: start.offset}}
	format := s.frame.Algorithm
	for {
		// The rest of the header's frame verifies the header; the trailer follows the content.
		err := s.pass(start.end())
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
