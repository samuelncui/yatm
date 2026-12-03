package device

import (
	"context"
	"fmt"
	"sync"
)

// Leases are the queue keys one Job attempt holds. The attempt's end releases every lease, even when
// the caller never reaches its own cleanup, except the ones retained for investigation.
type Leases struct {
	queue *Queue

	lock   sync.Mutex
	held   []lease
	closed bool
	// tapes holds the Tape resolution each configured name received when the attempt first leased it.
	tapes map[string]*tapeResolution
}

type lease struct {
	key string
	// retain keeps the key held after the attempt ends, for state that needs investigation.
	retain bool
}

// NewLeases starts the leases of one attempt.
func (q *Queue) NewLeases() *Leases { return &Leases{queue: q} }

// Acquire waits for key and holds it until Release. A key the attempt already holds is not queued
// again. onWait observes an actual wait, so a caller can publish its waiting phase; it runs outside
// every lock of this package.
func (l *Leases) Acquire(ctx context.Context, key string, onWait func()) error {
	if l.Holds(key) {
		return nil
	}
	if err := l.queue.acquire(ctx, key, onWait); err != nil {
		return err
	}

	// Register the hold before it is used; an attempt that ended meanwhile gives it back.
	l.lock.Lock()
	defer l.lock.Unlock()
	if l.closed {
		l.queue.release(key)
		return fmt.Errorf("job attempt ended while acquiring %q", key)
	}
	l.held = append(l.held, lease{key: key})
	return nil
}

// tapeResolved is the resolution the attempt received for a configured Tape name, nil before its first
// use.
func (l *Leases) tapeResolved(device string) *tapeResolution {
	l.lock.Lock()
	defer l.lock.Unlock()
	return l.tapes[device]
}

// Holds reports whether the attempt holds key.
func (l *Leases) Holds(key string) bool {
	l.lock.Lock()
	defer l.lock.Unlock()
	for _, held := range l.held {
		if held.key == key {
			return true
		}
	}
	return false
}

// Retain keeps a held key through the attempt's end and records why the device stays unavailable.
// A key the attempt does not hold is ignored.
func (l *Leases) Retain(key, detail string) {
	l.lock.Lock()
	defer l.lock.Unlock()
	for index := range l.held {
		if l.held[index].key == key {
			l.held[index].retain = true
			l.queue.MarkUnavailable(key, detail)
			return
		}
	}
}

// Release gives back every lease that is not retained; later calls and later Acquire calls find
// nothing to release.
func (l *Leases) Release() {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.closed = true
	for _, held := range l.held {
		if !held.retain {
			l.queue.release(held.key)
		}
	}
	l.held = nil
}
