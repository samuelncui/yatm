package transfer

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"sync"
	"sync/atomic"
)

// transfer owns a file's buffers, concurrent consumers and terminal outcomes.
type transfer struct {
	copyer                                    *StreamCopyer
	reads                                     chan<- *transfer // the queue of the run's readers
	job                                       *writeJob
	ahead                                     *readAhead
	turn                                      *fileTurn // nil for a source that waits for no turns
	start                                     int64
	chunks                                    chan *chunkBuffer
	hashes                                    chan *chunkBuffer
	readDone, hashDone, sourceDone, writeDone chan struct{}
	sourceReady, laneDone                     chan struct{}
	sourceReadyOnce                           sync.Once
	readTurn, writeTurn                       <-chan struct{}
	stop                                      chan struct{}
	stopOnce, hashOnce                        sync.Once
	readErr, sourceErr, hashErr               error
	digest                                    []byte
	noContent                                 bool
	admitted                                  bool
	publications                              []publicationTurn
	targets                                   sync.WaitGroup
}

func newTransfer(c *StreamCopyer, job *writeJob, ahead *readAhead, start int64) *transfer {
	// Channels hold references; backing capacity is shared across every admitted transfer.
	size := int64(0)
	if job.stat != nil {
		size = job.stat.size
	}
	capacity := max(1, int((min(size, ahead.window)+batchSize-1)/batchSize))
	t := &transfer{
		copyer: c, job: job, ahead: ahead, start: start,
		chunks:   make(chan *chunkBuffer, capacity),
		readDone: make(chan struct{}), hashDone: make(chan struct{}), sourceDone: make(chan struct{}),
		writeDone: make(chan struct{}), stop: make(chan struct{}),
		noContent: job.itemError != nil || job.skipContent || job.cacheHit || (job.reader == nil && job.contentSource == nil),
	}
	if job.contentSource != nil {
		t.sourceReady = make(chan struct{})
	}
	if !t.noContent && c.hashPolicy.producesHash() {
		// A source fills its turn without waiting for the hash; the buffer memory bounds what it holds.
		hashes := 4
		if c.turns != nil {
			hashes = capacity
		}
		t.hashes = make(chan *chunkBuffer, hashes)
	}
	return t
}

func (t *transfer) abort() { t.stopOnce.Do(func() { close(t.stop) }) }

func (t *transfer) wait(turn <-chan struct{}) bool {
	// A run that stopped hard starts nothing more, even where the turn is free as well.
	select {
	case <-t.copyer.hardStop:
		return false
	default:
	}
	if turn == nil {
		return true
	}
	select {
	case <-turn:
		return true
	case <-t.copyer.hardStop:
		return false
	}
}

func (t *transfer) hashContent() {
	// Digest completion cannot strand a target after a hash panic.
	defer close(t.hashDone)
	if t.hashes == nil {
		return
	}
	defer func() {
		if value := recover(); value != nil {
			t.hashErr = t.copyer.fatalPanic("hash consumer", value)
		}
		for chunk := range t.hashes {
			chunk.release()
		}
	}()
	sha := sha256Pool.Get().(hash.Hash)
	defer sha256Pool.Put(sha)
	sha.Reset()
	for chunk := range t.hashes {
		func() { defer chunk.release(); _, _ = sha.Write(chunk.data) }()
	}
	if t.readErr == nil {
		t.digest = sha.Sum(nil)
	}
}

func (t *transfer) publishHash() {
	// Only logically admitted work publishes a computed digest into public item facts.
	<-t.hashDone
	<-t.readDone
	t.hashOnce.Do(func() {
		if t.noContent {
			return
		}
		t.job.setHash(t.digest)
		if t.readErr == nil && t.hashErr == nil {
			t.job.validateHash()
		}
	})
}

func (t *transfer) cacheSource() {
	// Source path identity remains stable until this completion.
	defer func() {
		if value := recover(); value != nil {
			t.copyer.fatalPanic("source cache", value)
		}
	}()
	t.publishHash()
	<-t.sourceDone
	// A source whose Close failed, including a decoder that rejected its plaintext, has no hash
	// worth storing. sourceErr is set before sourceDone closes.
	if t.sourceErr == nil && t.job.sourcePath != "" {
		t.copyer.refreshCachePath(t.job.sourcePath, t.job.baseJob, false)
	}
}

func (t *transfer) run(ctx context.Context, out chan<- *baseJob, writing chan struct{}, cntr *counter, ended *sync.Map) {
	// Reading and hashing can run ahead while target data remains ordered.
	c := t.copyer
	unstarted := t.job.contentSource != nil && c.markUnstarted(ctx, t.job.baseJob)
	if unstarted {
		t.noContent = true
	}
	go c.wrap(t.hashContent)
	if t.job.contentSource != nil {
		t.reads <- t
	}
	active, turnReleased := false, false
	defer func() {
		if value := recover(); value != nil {
			t.job.itemError = t.copyer.fatalPanic("transfer", value)
		}
		t.abort()
		if !turnReleased {
			// A stopped content source may still be recording its observed size.
			if t.job.contentSource != nil {
				<-t.readDone
			}
			t.awaitStreamTarget()
			t.finishWrite()
		}
		for chunk := range t.chunks {
			chunk.release()
		}
		<-t.readDone
		<-t.hashDone
		<-t.sourceDone
		if active {
			t.cacheSource()
		}

		// The settled source and fully written data release an overlapped member's ordered lane.
		if t.laneDone != nil {
			close(t.laneDone)
		}

		// Failed or unstarted outputs release in reservation order after the source cache settles.
		for _, turn := range t.publications {
			if turn.release != nil {
				turn.release()
			}
		}
		t.targets.Wait()
		t.job.itemError = errors.Join(t.job.itemError, t.sourceErr)
		c.publish(out, t.job.baseJob)
	}()

	// The public graceful-stop boundary remains logical Copy admission, not speculative Read.
	if !t.wait(t.writeTurn) {
		return
	}
	if !t.admitted {
		select {
		case writing <- struct{}{}:
		case <-c.hardStop:
			return
		}
	}
	held := true
	defer func() {
		if held {
			<-writing
		}
	}()
	if unstarted || (t.job.contentSource == nil && c.markUnstarted(ctx, t.job.baseJob)) {
		return
	}
	t.ahead.advance(t.job.order, t.start)
	t.job.startWrite()
	active = true
	atomic.AddInt64(&cntr.files, 1)

	// Targetless and cache-hit work still consumes bounded read progress without a target writer.
	if t.noContent {
		if t.job.cacheHit && t.job.stat != nil {
			atomic.AddInt64(&cntr.bytes, t.job.stat.size)
		}
	} else {
		t.writeContent(cntr, ended)
	}
	<-writing
	held = false
	t.awaitStreamTarget()
	t.finishWrite()
	turnReleased = true
}

// awaitStreamTarget waits until a stream target has finished this member, before the next one opens.
func (t *transfer) awaitStreamTarget() {
	for _, spec := range t.job.outputs {
		if spec.content != nil {
			t.targets.Wait()
			return
		}
	}
}

func (t *transfer) finishWrite() {
	// The next data producer need not wait for hash, Close, metadata or results.
	end := t.start
	if t.job.stat != nil {
		end += t.job.stat.size
	}
	t.ahead.advance(t.job.order+1, end)
	close(t.writeDone)
}

func (t *transfer) stopped() bool {
	if t.job.endpoints && t.copyer.ctx.Err() != nil {
		return true
	}
	select {
	case <-t.stop:
		return true
	case <-t.copyer.hardStop:
		return true
	default:
		return false
	}
}

func (t *transfer) stoppedError() error {
	if t.job.endpoints && t.copyer.ctx.Err() != nil {
		return t.copyer.ctx.Err()
	}
	return fmt.Errorf("source prefetch stopped")
}

func (t *transfer) stopEndpoint(err error) {
	if err != nil {
		t.copyer.setCallbackStop(err)
		t.copyer.setError(err)
	}
}
