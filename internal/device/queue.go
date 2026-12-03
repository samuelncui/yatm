// Package device is the device layer of Media. It owns the configured Tape drives, Disc devices and Hard
// disks: listing them without I/O, the queue and the per-attempt leases that serialize their use, the
// retention of a device that needs investigation, the identification of the medium in a device, every
// user script the three kinds run (identify, encrypt, format, mount, unmount, burn) and an attempt's
// native access to a leased Tape drive. It knows nothing of the data format written on a medium, the
// Library or the Job flow.
package device

import (
	"context"
	"fmt"
	"sync"
)

// TapeKey is the lease key of one Tape drive, named by its resolved identity.
func TapeKey(device string) string {
	return fmt.Sprintf("tape:%s", device)
}

// VolumeKey is the lease key of one Volume identity, or of a Hard disk by its canonical device.
func VolumeKey(uuid string) string {
	return fmt.Sprintf("volume:%s", uuid)
}

// Queue serializes Tape devices, Discs and Volume leases, and remembers why a key was retained for
// investigation. Contention waits instead of failing the Job, and waiters are admitted in arrival
// order so a long-running holder cannot starve an earlier request.
type Queue struct {
	lock        sync.Mutex
	held        map[string]struct{}
	waiters     map[string][]chan struct{}
	unavailable map[string]string
}

func NewQueue() *Queue {
	return &Queue{held: make(map[string]struct{}), waiters: make(map[string][]chan struct{}), unavailable: make(map[string]string)}
}

// TryAcquire reserves a free key without waiting, for operator-bound requests that report a busy
// resource instead of blocking their response. The release is for the one reservation.
func (q *Queue) TryAcquire(key string) (func(), bool) {
	q.lock.Lock()
	defer q.lock.Unlock()
	if _, busy := q.held[key]; busy {
		return nil, false
	}
	q.held[key] = struct{}{}
	return func() { q.release(key) }, true
}

// Held reports whether any owner currently holds the key.
func (q *Queue) Held(key string) bool {
	q.lock.Lock()
	defer q.lock.Unlock()
	_, busy := q.held[key]
	return busy
}

// MarkUnavailable records why a key stays held after its holder ended.
func (q *Queue) MarkUnavailable(key, detail string) {
	q.lock.Lock()
	defer q.lock.Unlock()
	q.unavailable[key] = detail
}

// Unavailable is the recorded reason a key was retained, empty when there is none.
func (q *Queue) Unavailable(key string) string {
	q.lock.Lock()
	defer q.lock.Unlock()
	return q.unavailable[key]
}

// acquire waits for key and owns it on return. onWait observes an actual wait; it runs outside the queue
// lock.
func (q *Queue) acquire(ctx context.Context, key string, onWait func()) error {
	// A caller that is already canceled never takes or waits for the resource.
	if err := ctx.Err(); err != nil {
		return err
	}

	// Take the key at once when it is free, else a FIFO slot behind its holder.
	q.lock.Lock()
	if _, busy := q.held[key]; !busy {
		q.held[key] = struct{}{}
		q.lock.Unlock()
		return nil
	}
	ready := make(chan struct{})
	q.waiters[key] = append(q.waiters[key], ready)
	q.lock.Unlock()

	// Report the wait outside the queue lock; the caller may publish a waiting phase.
	if onWait != nil {
		onWait()
	}
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		q.lock.Lock()
		defer q.lock.Unlock()
		if dropWaiter(q.waiters, key, ready) {
			return ctx.Err()
		}
		// The slot was handed over while this caller gave up; pass it on instead of leaking it.
		q.handover(key)
		return ctx.Err()
	}
}

// release hands the key to the first waiter, or marks it free when nobody waits.
func (q *Queue) release(key string) {
	q.lock.Lock()
	defer q.lock.Unlock()
	q.handover(key)
}

// handover transfers the key while the queue lock is held, so the resource is never briefly free.
func (q *Queue) handover(key string) {
	waiting := q.waiters[key]
	if len(waiting) == 0 {
		delete(q.held, key)
		return
	}
	next := waiting[0]
	if len(waiting) == 1 {
		delete(q.waiters, key)
	} else {
		q.waiters[key] = waiting[1:]
	}
	close(next)
}

// dropWaiter removes one still-queued waiter and reports whether it was found.
func dropWaiter(waiters map[string][]chan struct{}, key string, ready chan struct{}) bool {
	waiting := waiters[key]
	for index, candidate := range waiting {
		if candidate != ready {
			continue
		}
		if len(waiting) == 1 {
			delete(waiters, key)
		} else {
			remaining := append(waiting[:index:index], waiting[index+1:]...)
			waiters[key] = remaining
		}
		return true
	}
	return false
}
