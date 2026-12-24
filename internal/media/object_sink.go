package media

import (
	"context"
	"sync"

	"github.com/samuelncui/yatm/internal/compression"
)

// objectSink is the one buffer in front of a packed object. The codec puts each byte where the object
// takes it from, so nothing copies it again: a ring of whole write units, which on a Tape are records.
//
// Three goroutines go around the ring behind each other. The codec's output goroutine fills it through
// Write. One writes the object, so that a Tape keeps streaming while what fills the buffer falters; once
// it runs empty, the buffer fills up before the next write, because a drive that waits for every record
// stops and repositions each time. For a Media series member the third hands keep what the Media
// accepted, and only then is the space free again. The lane calls every other method.
type objectSink struct {
	buffer []byte
	unit   int
	keep   keeper
	work   sync.WaitGroup

	mu      sync.Mutex
	changed *sync.Cond // signals every change below
	ctx     context.Context
	// in, out and kept count the bytes that Write put in, the object accepted and keep has passed; the
	// buffer holds those from kept to in.
	in, out, kept uint64
	filling       bool // the object waits until the buffer is full or has all there is
	ended         bool // no more bytes come
	dropped       bool // the object gets no more of them
	written       bool // the object got its last one
	err           error
	// keepErr is the failure of keep, which also is err unless the object failed before.
	keepErr error
}

// keeper takes what the Media accepted of an object, in order; it is empty when nothing follows the object.
type keeper struct {
	take func([]byte) error
	// turn is what take is best given at once, one turn of its disk; 0 leaves it to the buffer.
	turn int64
}

// objectWriteBytes is the most one write gives an object, after which keep may have it. A small buffer is
// written in more parts, so that it does not run empty with each.
const objectWriteBytes = 1 << 20

// newObjectBuffer returns a buffer for the objects of one Media write, whose write units have unit bytes. It
// holds one write unless bytes says more or less.
func newObjectBuffer(bytes int64, unit int) []byte {
	if bytes == 0 {
		bytes = objectWriteBytes
	}
	return make([]byte, max(int(bytes)/unit, 1)*unit)
}

// newObjectSink starts writing to object through buffer, which nothing else may use until end returns.
func newObjectSink(ctx context.Context, buffer []byte, object objectWriter, keep keeper) *objectSink {
	s := &objectSink{buffer: buffer, unit: object.Unit(), keep: keep, ctx: ctx, filling: true}
	s.changed = sync.NewCond(&s.mu)
	s.work.Add(1)
	go s.run(object)
	if keep.take != nil {
		s.work.Add(1)
		go s.follow()
	}
	return s
}

// use makes ctx the context of the writes from now on.
func (s *objectSink) use(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
}

// span returns the part of the buffer that holds the bytes from at to end, or its first part when they
// wrap around, with at most bytes.
func (s *objectSink) span(at, end uint64, most int) []byte {
	from := int(at % uint64(len(s.buffer)))
	return s.buffer[from:min(len(s.buffer), from+min(int(end-at), most))]
}

// Write puts frames into the buffer. It returns what stopped the object at the next call.
func (s *objectSink) Write(frames []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := 0
	for taken < len(frames) {
		size := uint64(len(s.buffer))
		for s.in-s.kept == size && s.err == nil {
			s.changed.Wait()
		}
		if s.err != nil {
			return taken, s.err
		}

		// Only this goroutine fills free space, so it copies without the lock.
		free := s.span(s.in, s.kept+size, len(s.buffer))
		s.mu.Unlock()
		n := copy(free, frames[taken:])
		s.mu.Lock()
		s.in += uint64(n)
		taken += n
		if s.in-s.kept == size {
			s.changed.Broadcast()
		}
	}
	return taken, nil
}

// end returns once nothing is written any more, after the codec has stopped. Without drop the object
// first gets what the buffer holds, filled up to a whole unit by a skippable frame, which runs through
// another when the rest of this one cannot hold the frame's header. It returns what stopped the object.
func (s *objectSink) end(drop bool) error {
	if fill := (s.unit - int(s.in%uint64(s.unit))) % s.unit; !drop && fill > 0 {
		for fill < compression.MinPaddingBytes {
			fill += s.unit
		}
		_, _ = s.Write(compression.AppendPadding(nil, fill))
	}
	s.mu.Lock()
	s.ended, s.dropped = true, s.dropped || drop
	s.changed.Broadcast()
	s.mu.Unlock()
	s.work.Wait()
	return s.err
}

// run writes the object, whole units at a time, straight from the buffer.
func (s *objectSink) run(object objectWriter) {
	defer s.work.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		s.written = true
		s.changed.Broadcast()
	}()
	most := max(min(objectWriteBytes, len(s.buffer)/16)/s.unit, 1) * s.unit
	for {
		// A drive that ran out of data waits until the buffer can keep it streaming again.
		for s.filling && s.in-s.out < uint64(len(s.buffer)) && !s.ended && s.err == nil {
			s.changed.Wait()
		}
		s.filling = false
		held := (s.in - s.out) / uint64(s.unit) * uint64(s.unit)
		if s.dropped || s.err != nil || held == 0 && s.ended {
			return
		}
		if held == 0 {
			s.filling = true
			s.changed.Broadcast()
			continue
		}

		// Held bytes stay where they are until keep has passed them too.
		ctx, part := s.ctx, s.span(s.out, s.out+held, most)
		s.mu.Unlock()
		n, err := object.Write(ctx, part)
		s.mu.Lock()
		s.out += uint64(n)
		if s.keep.take == nil {
			s.kept = s.out
		}
		if s.err == nil {
			s.err = err
		}
		s.changed.Broadcast()
	}
}

// follow hands keep what the object accepted, in order and all of it, also after a cancellation: a turn at
// a time, and less only once the object has ended or something waits for the space.
func (s *objectSink) follow() {
	defer s.work.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	turn := max(len(s.buffer)/4, 1)
	if s.keep.turn > 0 {
		turn = min(turn, int(s.keep.turn))
	}
	for {
		for !s.written && (s.out == s.kept || s.out-s.kept < uint64(turn) && !s.filling && s.in-s.kept < uint64(len(s.buffer))) {
			s.changed.Wait()
		}
		if s.out == s.kept {
			return
		}
		part := s.span(s.kept, s.out, turn)
		s.mu.Unlock()
		err := s.keep.take(part)
		s.mu.Lock()
		if err != nil {
			if s.keepErr = err; s.err == nil {
				s.err = err
			}
			s.changed.Broadcast()
			return
		}
		s.kept += uint64(len(part))
		s.changed.Broadcast()
	}
}
