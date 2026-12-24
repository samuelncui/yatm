package transfer

import (
	"fmt"
	"slices"
	"sync"
)

const (
	transferLimit = 256
	// headChunks is the least backing that ordered read-ahead leaves for the file being written.
	headChunks = 8
	// MinBufferMemory is the least buffer memory of a run, with room for the head beside speculative reads.
	MinBufferMemory = 2 * headChunks * batchSize
)

// readAhead owns one run's backing allocations and logical window.
// Its reservations protect the ordered head without changing item feed capacity.
type readAhead struct {
	copyer  *StreamCopyer
	ordered bool
	// window is the run's buffer memory; chunks is the same in backing allocations, and reserved the
	// part of them that ordered read-ahead leaves for the head.
	window           int64
	chunks, reserved int

	lock sync.Mutex
	// waiters wait for the budget in the order they came.
	waiters    []*budgetWaiter
	free       chan *chunkBuffer
	head       uint64
	position   int64
	used       int
	futureUsed int
	closed     bool
}

func newReadAhead(c *StreamCopyer) *readAhead {
	chunks := int(c.bufferMemory / batchSize)
	b := &readAhead{
		copyer: c, ordered: c.toDevice.linear,
		window: int64(chunks) * batchSize, chunks: chunks, reserved: headChunks,
		free: make(chan *chunkBuffer, chunks),
	}
	// The head asks for a turn only with room for all of it, so speculative reads leave that much.
	if c.schedule.Scheduler != nil {
		b.reserved = max(b.reserved, chunkCount(c.schedule.TurnBytes))
	}
	return b
}

// chunkCount is how many chunks hold n bytes.
func chunkCount(n int64) int { return int((n + batchSize - 1) / batchSize) }

var (
	errReadAheadTransfer = fmt.Errorf("read-ahead stopped by transfer")
	errReadAheadPipeline = fmt.Errorf("read-ahead stopped by pipeline failure")
)

// budgetWaiter is a call that waits until try reports done. Whoever changes the budget runs try for it, so
// a change wakes only the callers it lets go on.
type budgetWaiter struct {
	try  func() bool
	done chan struct{} // closed once try has reported done
}

// await runs try under the budget lock until it reports done, again after each change of the budget. Either
// stop ends the wait, and is observed before the first attempt. try must not unlock the budget lock.
func (b *readAhead) await(stop <-chan struct{}, try func() bool) error {
	stopped := func() error {
		select {
		case <-stop:
			return errReadAheadTransfer
		case <-b.copyer.hardStop:
			return errReadAheadPipeline
		default:
			return nil
		}
	}
	b.lock.Lock()
	if err := stopped(); err != nil || try() {
		b.lock.Unlock()
		return err
	}
	w := &budgetWaiter{try: try, done: make(chan struct{})}
	b.waiters = append(b.waiters, w)
	b.lock.Unlock()

	select {
	case <-w.done:
		return nil
	case <-stop:
	case <-b.copyer.hardStop:
	}

	// A wait that ended together with the stop keeps what it got, which its caller gives back.
	b.lock.Lock()
	defer b.lock.Unlock()
	if i := slices.Index(b.waiters, w); i >= 0 {
		b.waiters = slices.Delete(b.waiters, i, i+1)
		return stopped()
	}
	return nil
}

func (b *readAhead) wait(
	order uint64, position int64, want int, eof bool, stop <-chan struct{},
) (int, error) {
	// Limit a read operation independently of its backing allocation.
	if want <= 0 {
		return 0, nil
	}
	want = min(want, batchSize)
	allowed := 0
	err := b.await(stop, func() bool {
		if !b.ordered || (eof && order <= b.head) {
			allowed = want
			if eof {
				allowed = 1
			}
			return true
		}
		distance := position - b.position
		if distance >= b.window {
			return false
		}
		allowed = want
		if distance > 0 {
			allowed = min(allowed, int(b.window-distance))
		}
		return true
	})
	return allowed, err
}

func (b *readAhead) acquire(order uint64, stop <-chan struct{}) (*chunkBuffer, error) {
	var chunk *chunkBuffer
	err := b.await(stop, func() bool {
		chunk = b.take(order)
		return chunk != nil
	})
	return chunk, err
}

// room returns how many chunks a file may take now. The caller holds the budget lock.
func (b *readAhead) room(order uint64) int {
	free := b.chunks - b.used
	if b.ordered && order > b.head {
		free = min(free, b.chunks-b.reserved-b.futureUsed)
	}
	return free
}

// take returns a chunk when the file may take one now, else nil. The caller holds the budget lock.
func (b *readAhead) take(order uint64) *chunkBuffer {
	if b.room(order) <= 0 {
		return nil
	}

	// Allocate lazily under the same owner that accounts live backing credits.
	var chunk *chunkBuffer
	select {
	case chunk = <-b.free:
	default:
		chunk = chunkPool.Get().(*chunkBuffer)
	}
	b.used++
	chunk.future = b.ordered && order > b.head
	if chunk.future {
		b.futureUsed++
	}
	chunk.data = chunk.data[:cap(chunk.data)]
	chunk.refs = 1
	chunk.owner = b
	return chunk
}

// next returns a chunk and how many of want bytes to read at position without waiting, or nil when the
// file may not read on now.
func (b *readAhead) next(order uint64, position int64, want int) (*chunkBuffer, int) {
	b.lock.Lock()
	defer b.lock.Unlock()
	if b.ordered {
		distance := position - b.position
		if distance >= b.window {
			return nil, 0
		}
		want = int(min(int64(want), b.window-distance))
	}
	chunk := b.take(order)
	if chunk == nil {
		return nil, 0
	}
	return chunk, want
}

// awaitRoom waits until the file may read n more bytes at position without waiting for its consumers,
// so a turn is asked for only when it can be used in full. n is at most the reserved chunks.
func (b *readAhead) awaitRoom(order uint64, position, n int64, stop <-chan struct{}) error {
	return b.await(stop, func() bool { return b.fits(order, position, n) })
}

// hasRoom reports whether awaitRoom would return at once.
func (b *readAhead) hasRoom(order uint64, position, n int64) bool {
	b.lock.Lock()
	defer b.lock.Unlock()
	return b.fits(order, position, n)
}

func (b *readAhead) fits(order uint64, position, n int64) bool {
	if b.ordered && position-b.position+n > b.window {
		return false
	}
	return b.room(order) >= chunkCount(n)
}

func (b *readAhead) release(chunk *chunkBuffer) {
	// Last-reference release returns backing storage only to this run's bounded pool.
	b.lock.Lock()
	defer b.lock.Unlock()
	b.used--
	if chunk.future {
		b.futureUsed--
	}
	chunk.future = false
	if b.closed {
		// A content writer may hold a chunk longer than the run takes.
		chunk.owner = nil
		chunkPool.Put(chunk)
		return
	}
	b.free <- chunk
	b.notify()
}

func (b *readAhead) close() {
	// The dispatcher joins every child before returning this run's unreferenced backing.
	b.lock.Lock()
	defer b.lock.Unlock()
	b.closed = true
	for {
		select {
		case chunk := <-b.free:
			chunk.owner = nil
			chunk.future = false
			chunkPool.Put(chunk)
		default:
			return
		}
	}
}

func (b *readAhead) advance(order uint64, position int64) {
	// Random targets do not constrain reads by a consumed-content frontier.
	if !b.ordered {
		return
	}

	// Only the ordered writer moves the head and consumed-content frontier.
	b.lock.Lock()
	defer b.lock.Unlock()
	if order < b.head || (order == b.head && position <= b.position) {
		return
	}
	b.head = order
	b.position = max(b.position, position)
	b.notify()
}

// notify lets every waiter go on that the changed budget allows. The caller holds the budget lock across its
// state change and this call.
func (b *readAhead) notify() {
	b.waiters = slices.DeleteFunc(b.waiters, func(w *budgetWaiter) bool {
		if !w.try() {
			return false
		}
		close(w.done)
		return true
	})
}
