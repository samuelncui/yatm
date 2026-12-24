package transfer

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	sha256 "github.com/minio/sha256-simd"
)

const batchSize = 1 * 1024 * 1024

// endpointMembers bounds stream members in flight when native target completion overlaps the
// lane: the reading member plus three completing ones. Completing members hold no content
// backing, only their output descriptors and unpublished temporaries.
const endpointMembers = 4

var sha256Pool = &sync.Pool{New: func() interface{} { return sha256.New() }}

// chunkBuffer shares immutable content; the final reference returns one backing allocation.
type chunkBuffer struct {
	data   []byte
	refs   int32
	owner  *readAhead
	future bool
}

// New is also the private allocation seam used by resource-lifetime checks.
var chunkPool = sync.Pool{New: func() interface{} {
	return &chunkBuffer{data: make([]byte, batchSize)}
}}

func (c *chunkBuffer) retain() *chunkBuffer {
	atomic.AddInt32(&c.refs, 1)
	return c
}

func (c *chunkBuffer) release() {
	if atomic.AddInt32(&c.refs, -1) != 0 {
		return
	}
	if c.owner != nil {
		c.owner.release(c)
		return
	}
	chunkPool.Put(c)
}

// copy admits bounded file lifetimes while data lanes and completion run independently.
func (c *StreamCopyer) copy(ctx context.Context, prepared <-chan *writeJob) <-chan *baseJob {
	// One owner dispatches transfer order; public result delivery remains independent.
	out := make(chan *baseJob, 128)
	ahead := newReadAhead(c)
	c.turns = newDiskTurns(c)
	reads, stopReaders := c.startReaders()
	writing := make(chan struct{}, max(c.toDevice.threads, 1))
	ended := new(sync.Map) // how each target device ended
	cntr := new(counter)
	done := make(chan struct{})
	reported := make(chan struct{})
	go c.wrap(func() {
		defer close(reported)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.submit(&EventUpdateProgress{Bytes: atomic.LoadInt64(&cntr.bytes), Files: atomic.LoadInt64(&cntr.files)})
			case <-done:
				c.submit(&EventUpdateProgress{Bytes: atomic.LoadInt64(&cntr.bytes), Files: atomic.LoadInt64(&cntr.files), Finished: true})
				return
			}
		}
	})

	// Managed children retain their own resources until completion; ordered turns end at data EOF.
	go c.wrap(func() {
		var children, finishing sync.WaitGroup
		members := make(chan struct{}, endpointMembers)
		defer func() {
			// Return backing only after all data, completion and cleanup owners have exited.
			children.Wait()
			finishing.Wait()
			stopReaders()
			ahead.close()
			c.turns.close()
			c.stopSpaceMonitors()
			close(done)
			<-reported
			close(out)
		}()
		ready := make(chan struct{})
		close(ready)
		var readTurn, writeTurn <-chan struct{} = ready, ready
		var offset int64
		publication := newPublicationOrder()
		for job := range prepared {
			// A source read from a stream follows earlier work, because its lane reads one member at a time.
			// Members with only random native targets release the lane once their source settles; others keep
			// it for their whole lifecycle. A native source of a stream target is read ahead like any other.
			overlapped, member := false, job.contentSource != nil
			if member {
				children.Wait()
				if c.finishesOffLane(job) {
					select {
					case members <- struct{}{}:
						overlapped = true
					case <-c.hardStop:
					}
				}
				if !overlapped {
					finishing.Wait()
				}
			}
			t := newTransfer(c, job, ahead, offset)
			t.reads = reads
			if job.stat != nil {
				offset += job.stat.size
			}
			if c.fromDevice.linear {
				t.readTurn, readTurn = readTurn, t.readDone
			}
			if c.toDevice.linear {
				t.writeTurn, writeTurn = writeTurn, t.writeDone
			}
			t.reservePublications(publication)

			// Reserve random-target writers in source dispatch order before their readers can hold backing.
			// Linear targets instead keep speculative readers ahead of their single ordered data lane.
			if !c.toDevice.linear {
				select {
				case writing <- struct{}{}:
					t.admitted = true
				case <-c.hardStop:
				}
			}
			if overlapped {
				t.laneDone = make(chan struct{})
				finishing.Add(1)
				go c.wrap(func() {
					defer finishing.Done()
					defer func() { <-members }()
					defer job.releaseSlot()
					t.run(ctx, out, writing, cntr, ended)
				})
				select {
				case <-t.laneDone:
				case <-c.hardStop:
					continue
				}
			} else if member {
				t.run(ctx, out, writing, cntr, ended)
				job.releaseSlot()
			}
			if member {
				if job.stat != nil {
					offset += job.stat.size
				}
				continue
			}
			// Files are read in the order they are dispatched, whichever goroutine writes them.
			reads <- t
			children.Add(1)
			go c.wrap(func() {
				defer children.Done()
				defer job.releaseSlot()
				t.run(ctx, out, writing, cntr, ended)
			})
		}
	})
	return out
}

// startReaders starts as many readers as the source device reads files at once and returns their queue.
// Each takes one file after another, so a disk sees that many requests and no more, however many files
// are ready, and none of the files behind it waits for anything but its place in the queue. The head of an
// ordered target is always the oldest file here, so a reader has it.
func (c *StreamCopyer) startReaders() (reads chan *transfer, stop func()) {
	reads = make(chan *transfer, transferLimit)
	var readers sync.WaitGroup
	for range max(c.fromDevice.threads, 1) {
		readers.Add(1)
		go c.wrap(func() {
			defer readers.Done()
			for t := range reads {
				t.readContent()
			}
		})
	}
	return reads, func() {
		close(reads)
		readers.Wait()
	}
}

// finishesOffLane reports whether an endpoint member may complete its targets after the next
// member opens. ContentWriter Finish and linear-target Close stay ordered inside the lane, and
// only dispatch-ordered publication keeps same-path winners once completion overlaps.
func (c *StreamCopyer) finishesOffLane(job *writeJob) bool {
	if c.toDevice.linear || !c.ordersPublication() {
		return false
	}
	for _, spec := range job.outputs {
		if spec.content != nil {
			return false
		}
	}
	return true
}
