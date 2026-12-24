package transfer

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// ErrClosed reports a turn asked of a closed Stream.
var ErrClosed = errors.New("transfer stream closed")

// Scheduler gives the streams of each disk group turns at the group's one token. The holder does one
// full turn of sequential I/O and is never preempted; the token then passes by smooth weighted round
// robin among the streams waiting, and a stream with nothing to do is not waiting. Groups run in
// parallel.
type Scheduler struct {
	grouper *Grouper

	mu     sync.Mutex
	tokens map[string]*token // by Group.Key
}

// NewScheduler returns a Scheduler that groups paths with grouper. One Scheduler serves a process, so
// that every Job's streams take turns together.
func NewScheduler(grouper *Grouper) *Scheduler {
	return &Scheduler{grouper: grouper, tokens: make(map[string]*token)}
}

// Stream opens a stream of I/O at path, which may not exist yet, with turns of turnBytes. Its weight is
// its share of turns while it waits: 1 by default and higher for the stream that feeds a Tape; a weight
// below 1 counts as 1.
func (s *Scheduler) Stream(path string, weight int, turnBytes int64) (*Stream, error) {
	group, err := s.grouper.Group(path)
	if err != nil {
		return nil, err
	}

	// Streams of one group share its token.
	s.mu.Lock()
	t, ok := s.tokens[group.Key]
	if !ok {
		t = &token{}
		s.tokens[group.Key] = t
	}
	s.mu.Unlock()
	return &Stream{group: group, weight: max(weight, 1), budget: turnBytes, token: t, granted: make(chan struct{}, 1)}, nil
}

// token is the one turn token of a disk group.
type token struct {
	mu      sync.Mutex
	holder  *Stream
	waiting []*Stream // in arrival order, which breaks ties
}

// pass gives the free token to the waiting stream that smooth weighted round robin picks: each waiting
// stream earns its weight in credit, and the one with the most credit takes the turn and pays the total
// of the weights. A continuously waiting stream of weight w thus gets w turns for each turn of a
// weight-1 stream, spread evenly, and no waiting stream starves.
func (t *token) pass() {
	if len(t.waiting) == 0 {
		return
	}
	best, total := 0, 0
	for i, s := range t.waiting {
		s.credit += s.weight
		total += s.weight
		if s.credit > t.waiting[best].credit {
			best = i
		}
	}
	next := t.waiting[best]
	next.credit -= total
	t.waiting = slices.Delete(t.waiting, best, best+1)
	t.holder = next
	next.granted <- struct{}{}
}

// Stream is one file's I/O in a disk group, or the I/O of a run's small files there. One goroutine uses
// a Stream at a time.
type Stream struct {
	group   Group
	weight  int
	budget  int64
	token   *token
	granted chan struct{} // receives the token

	// credit and closed are guarded by token.mu.
	credit int
	closed bool
}

// Turn waits for the stream's next turn and returns its budget: the bytes of sequential I/O to do before
// asking again. Called by the holder, it ends the current turn and asks for the next in one step, so
// the holder competes with the streams already waiting. When ctx is canceled, Turn ends a held turn and
// returns without taking the token.
func (s *Stream) Turn(ctx context.Context) (int64, error) {
	t := s.token
	t.mu.Lock()
	if s.closed {
		t.mu.Unlock()
		return 0, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		s.releaseLocked()
		t.mu.Unlock()
		return 0, err
	}

	// Ask for the next turn; a held turn ends here and the token passes among all who wait.
	t.waiting = append(t.waiting, s)
	if t.holder == s {
		t.holder = nil
	}
	if t.holder == nil {
		t.pass()
	}
	t.mu.Unlock()

	select {
	case <-s.granted:
		return s.budget, nil
	case <-ctx.Done():
	}

	// A canceled wait leaves the queue, or passes on the token granted meanwhile.
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.holder == s {
		<-s.granted
		t.holder = nil
		t.pass()
	} else {
		t.waiting = slices.DeleteFunc(t.waiting, func(w *Stream) bool { return w == s })
	}
	return 0, ctx.Err()
}

// Release ends the current turn without asking for another, for a stream with nothing to do now. It
// does nothing when the stream does not hold the token.
func (s *Stream) Release() {
	s.token.mu.Lock()
	defer s.token.mu.Unlock()
	s.releaseLocked()
}

// Close ends the stream and releases the token if the stream holds it; Turn then returns ErrClosed.
func (s *Stream) Close() {
	s.token.mu.Lock()
	defer s.token.mu.Unlock()
	s.closed = true
	s.releaseLocked()
}

func (s *Stream) releaseLocked() {
	if s.token.holder != s {
		return
	}
	s.token.holder = nil
	s.token.pass()
}
