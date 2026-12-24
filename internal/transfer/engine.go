// Package transfer copies and hashes files between sources and targets. Its push engine accepts
// caller-owned items, reads each source once through bounded shared buffers, hashes the bytes it
// reads, writes native files or content endpoints, and reports every accepted item exactly once
// through one results callback. It is a push engine that the runners feed page by page.
package transfer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/sirupsen/logrus"
)

var (
	// errStreamClosed reports a submission after Close: the feed has ended for this run.
	errStreamClosed = errors.New("stream copyer is closed, it accepts no more items")
	// errStreamStopped reports a submission after a fatal pipeline failure ended the run.
	errStreamStopped = errors.New("stream copyer stopped by a pipeline failure")
)

// StreamCopyer is the push engine. The caller submits items, the engine reports every accepted item
// through one results callback, and Wait returns the run's terminal error.
//
// A run has exactly one cancellation checkpoint: Submit consults the context, the results
// callback error and an ended linear target before it accepts a batch. Every later stage
// runs on a context that never cancels, so it only drains and forwards what it holds; a stage
// that pulls an item it can no longer start marks it with the stopping reason, and the results
// stage is the only goroutine that invokes the caller's callback. A graceful stop therefore
// gives every accepted item exactly one result.
type StreamCopyer struct {
	*option
	ctx context.Context

	// readCh is the read buffer: Submit fills it, preparation drains it.
	readCh chan *baseJob

	// resultCh is the result buffer: the reporting stage fills it, the delivery stage drains it.
	resultCh chan Result
	// resultsDone is closed once the delivery stage returned, so the pipeline can order its own
	// shutdown after the last delivery.
	resultsDone chan struct{}

	// feedLock serializes Submit against Close, so a submit can never race a closed channel.
	feedLock sync.Mutex
	closed   bool

	running         sync.WaitGroup
	errLock         sync.Mutex
	err             error
	stopLock        sync.Mutex
	callbackStopErr error
	getDevice       func(in string) (string, error)
	availableSpace  func(mountPoint string) (int64, error)
	targetDirs      map[string]string         // Indexed parent paths; Submit is their sole owner.
	linearSpace     map[string]*spaceEstimate // Owned by the single linear writer until shutdown.
	linearTargetErr error                     // Guarded by stopLock: how the linear target ended.
	cacheStats      *cacheStats
	filesystem      transferFilesystem
	turns           *diskTurns // nil without a disk schedule

	// order numbers submitted items; a single submitter keeps it race-free.
	order uint64

	// countBytes and countFiles are the indexed totals of the feed, which is what a progress
	// consumer sizes its display from. Submit writes them while it feeds and the pipeline reads
	// them for its final event, and a caller is allowed to Close from another goroutine, so they
	// are atomic.
	countBytes atomic.Int64
	countFiles atomic.Int64

	// onResults receives one batch of results at a time, from one goroutine.
	onResults func([]Result) error

	// hardStop ends the pipeline without per-item accounting, for fatal failures.
	hardStop     chan struct{}
	hardStopOnce sync.Once

	closeOnce sync.Once

	eventCh chan Event
}

// NewStream builds a push engine. It returns creation and validation errors: a nil results
// callback or an invalid option combination.
//
// onResults is called from one goroutine, never concurrently. An error it returns is handled as
// a cancellation: already accepted items finish and are delivered normally, items still inside
// the read pipeline are delivered as failures with that error, the batch in hand is still
// submitted, the next Submit returns an error, and Wait returns it. A result that carries any
// error is delivered immediately as its own batch; results without an error are buffered until
// the delivery reaches WithResultBatch results, the result flush interval elapses, or Close
// flushes them.
func NewStream(ctx context.Context, onResults func([]Result) error, opts ...Option) (*StreamCopyer, error) {
	if onResults == nil {
		return nil, fmt.Errorf("new stream failed, results callback is nil")
	}

	opt, err := buildOption(opts...)
	if err != nil {
		return nil, err
	}
	getDevice, err := getMountpointResolver()
	if err != nil {
		return nil, err
	}

	c := &StreamCopyer{
		option:         opt,
		ctx:            ctx,
		readCh:         make(chan *baseJob, opt.readBuffer),
		resultCh:       make(chan Result, opt.resultBuffer),
		resultsDone:    make(chan struct{}),
		onResults:      onResults,
		eventCh:        make(chan Event, 256),
		hardStop:       make(chan struct{}),
		getDevice:      getDevice,
		availableSpace: availableSpace,
	}
	if opt.hashPolicy.producesHash() {
		c.cacheStats = &cacheStats{}
	}
	if opt.wrapFilesystem != nil {
		c.filesystem = opt.wrapFilesystem(c.fs())
	}

	// Account for the pipeline, event dispatch and result delivery before any of them starts.
	c.running.Add(3)
	go c.wrap(func() { defer c.running.Done(); c.eventLoop() })
	go c.wrap(func() { defer c.running.Done(); c.run(ctx) })
	go c.wrap(func() { defer c.running.Done(); defer close(c.resultsDone); c.deliver() })

	return c, nil
}

// buildOption applies every option in order, so a repeated value option is last-wins while the
// options that accumulate build on what came before them.
func buildOption(opts ...Option) (*option, error) {
	opt := newOption()
	for _, o := range opts {
		if o == nil {
			continue
		}
		opt = o(opt)
	}
	if err := opt.check(); err != nil {
		return nil, err
	}

	return opt, nil
}

// Submit accepts items. It blocks while the read buffer is full, so a caller that produces work
// faster than the pipeline reads it is slowed down instead of growing memory, and it returns an
// error once the run accepts no more work: after Close, after the context ended, after the
// results callback returned an error, or after a fatal pipeline failure.
//
// A single submitter is required, and Items must be submitted before Close. A nil item is a
// submission error that does not end the feed: it is recorded as the run's error, so Wait reports
// it, and the items submitted after it are still accepted.
func (c *StreamCopyer) Submit(items ...Item) error {
	// Check stopping reasons once per batch, so accepted work can still drain after a stop.
	if err := c.feedStop(); err != nil {
		// An ended linear target stays an item outcome: the items that reached it carry
		// the error, and the run itself is not a failure.
		if !checkErrorAbort(err) {
			c.setError(err)
		}
		return err
	}

	// Describe and hand off each item before reporting the batch's indexed totals.
	for _, item := range items {
		if item == nil {
			err := fmt.Errorf("submit failed, item is nil")
			c.setError(err)
			return err
		}

		// Orders are zero-based: the linear reorder buffer forwards from request zero.
		job := c.buildJob(item, c.order)
		c.order++
		if err := c.push(job); err != nil {
			c.setError(err)
			return err
		}
	}

	// Close must not end the pipeline while the feed still owns an event send. If it already
	// closed the feed, the pipeline's final count event owns the totals instead.
	c.feedLock.Lock()
	defer c.feedLock.Unlock()
	if !c.closed {
		c.submit(&EventUpdateCount{Bytes: c.countBytes.Load(), Files: c.countFiles.Load()})
	}
	return nil
}

// HardStopped returns a channel closed when a fatal pipeline failure ends per-item accounting.
// It does not signal normal completion, graceful stopping or physical source settlement. Call
// Close and Wait to settle resources and obtain the run's authoritative terminal error.
func (c *StreamCopyer) HardStopped() <-chan struct{} { return c.hardStop }

// Close ends the feed and drains the run: every item already submitted finishes
// and all dependent cache and Close work settle, the remaining results are flushed, and the run's
// cache summary is reported. It returns the run's terminal error, the same one Wait returns: a
// pipeline failure, a submission error, an error the results callback returned, or a flush
// failure. It is safe to call more than once.
func (c *StreamCopyer) Close() error {
	c.closeOnce.Do(func() {
		c.feedLock.Lock()
		if !c.closed {
			c.closed = true
			close(c.readCh)
		}
		c.feedLock.Unlock()

		c.running.Wait()
	})

	c.errLock.Lock()
	defer c.errLock.Unlock()
	return c.err
}

// Wait is Close: it drains the run and returns its terminal error. A caller that stopped the run
// gracefully reads the stopping error here.
func (c *StreamCopyer) Wait() error {
	return c.Close()
}

// push hands one job to the read buffer. It holds the feed lock, so Close cannot close the
// channel between the check and the send.
func (c *StreamCopyer) push(job *baseJob) error {
	// Keep channel ownership with the feed until this handoff has settled.
	c.feedLock.Lock()
	defer c.feedLock.Unlock()
	if c.closed {
		return errStreamClosed
	}

	// Snapshot indexed facts before another stage can update the job, and count them only if
	// the handoff succeeds, before Close can publish the pipeline's final totals.
	var files, size int64
	if job.itemError == nil && job.stat != nil {
		files, size = 1, job.stat.size
	}
	select {
	case c.readCh <- job:
		c.countFiles.Add(files)
		c.countBytes.Add(size)
		return nil
	case <-c.hardStop:
		return errStreamStopped
	}
}

// stopHard ends the pipeline immediately. Per-item accounting is not promised afterwards.
func (c *StreamCopyer) stopHard() {
	c.hardStopOnce.Do(func() {
		close(c.hardStop)
	})
}

// setCallbackStop records a results-callback error as the run's soft stop: the feed stops, and
// items that have not started are reported with this error.
func (c *StreamCopyer) setCallbackStop(err error) {
	c.stopLock.Lock()
	defer c.stopLock.Unlock()

	if c.callbackStopErr == nil {
		c.callbackStopErr = err
	}
}

// callbackStop reports the error the results callback returned, or nil.
func (c *StreamCopyer) callbackStop() error {
	c.stopLock.Lock()
	defer c.stopLock.Unlock()
	return c.callbackStopErr
}

// stopReason reports why the pipeline stopped taking work, or nil while it still takes items.
// The results callback, the caller's context and the ended linear target are the whole stop
// condition: the item feed checks it to end the feed, and a consuming stage checks it only to
// mark an item it can no longer start, which is how an accepted item keeps its single result.
func (c *StreamCopyer) stopReason(ctx context.Context) error {
	if err := c.callbackStop(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.linearTargetEnd()
}

// feedStop is stopReason plus the closed state, and it is what Submit checks before accepting a
// batch. A closed copyer still drains the items it accepted, so Close itself is not a stopping
// reason for an item that is already in the pipeline.
func (c *StreamCopyer) feedStop() error {
	if err := c.stopReason(c.ctx); err != nil {
		return err
	}
	c.feedLock.Lock()
	defer c.feedLock.Unlock()
	if c.closed {
		return errStreamClosed
	}
	return nil
}

// markUnstarted marks an item the pipeline stopped before starting, so the results stage reports
// it instead of dropping it. It reports whether the item must not be started.
func (c *StreamCopyer) markUnstarted(ctx context.Context, job *baseJob) bool {
	if job.itemError != nil {
		return true
	}
	reason := c.stopReason(ctx)
	if reason == nil {
		return false
	}
	job.itemError = NotStarted(reason)

	// An abandoned item is a run-level outcome too: an ended linear target is the one
	// stopping reason that stays an item outcome only, because the target already reports it.
	if !checkErrorAbort(reason) {
		c.setError(reason)
	}
	return true
}

// publish hands one finished job to the results stage. A hard stop drops it, because a fatal
// failure promises no per-item accounting.
func (c *StreamCopyer) publish(ch chan<- *baseJob, job *baseJob) {
	select {
	case ch <- job:
	case <-c.hardStop:
	}
}

// publishResult hands one finished result to the result buffer, which blocks while the delivery
// stage is behind. A hard stop drops it, because a fatal failure promises no per-item accounting.
func (c *StreamCopyer) publishResult(result Result) {
	select {
	case c.resultCh <- result:
	case <-c.hardStop:
	}
}

func (c *StreamCopyer) setError(err error) {
	if err == nil {
		return
	}
	c.errLock.Lock()
	defer c.errLock.Unlock()
	if c.err == nil {
		c.err = err
	}
}

// endLinearTarget ends the linear target when err describes the whole device. How it ended is the reason of
// every item that no longer starts.
func (c *StreamCopyer) endLinearTarget(err error) {
	if !c.toDevice.linear {
		return
	}
	if err = mappingError(err); !checkErrorAbort(err) {
		return
	}
	c.stopLock.Lock()
	defer c.stopLock.Unlock()
	if c.linearTargetErr == nil {
		c.linearTargetErr = endReason(err)
	}
}

// linearTargetEnd reports how the linear target ended, or nil while it takes files.
func (c *StreamCopyer) linearTargetEnd() error {
	c.stopLock.Lock()
	defer c.stopLock.Unlock()
	return c.linearTargetErr
}

// run owns the pipeline. It drains in dependency order, so a hard stop leaves jobs behind and
// closes every stage that is still connected. It closes the result buffer on every path,
// including a fatal panic, and waits for the delivery stage before it closes the event channel:
// the caller has seen every result by the time the last event is delivered. The intermediate
// finished flags describe their own counter, not the results, so they may arrive before the
// final flush.
func (c *StreamCopyer) run(ctx context.Context) {
	defer close(c.eventCh)
	defer c.reportCacheStats()
	defer func() {
		close(c.resultCh)
		<-c.resultsDone
	}()

	// The feed is Submit: preparation consumes the read buffer directly.
	prepared := c.prepare(ctx, c.readCh)
	copyed := c.copy(ctx, prepared)
	c.report(copyed)

	for range c.readCh {
	}
	for job := range prepared {
		job.finishSource()
		job.releaseSlot()
	}
	for range copyed {
	}

	// The feed ended when the read buffer closed, so the indexed totals are final.
	c.submit(&EventUpdateCount{Bytes: c.countBytes.Load(), Files: c.countFiles.Load(), Finished: true})
}

// eventLoop is the only goroutine that calls the event handler, so the handler never runs
// concurrently. It drains the events even without a handler.
func (c *StreamCopyer) eventLoop() {
	handler := c.eventHandler
	for e := range c.eventCh {
		if handler != nil {
			c.deliverEvent(handler, e)
		}
	}
}

func (c *StreamCopyer) logf(l logrus.Level, format string, args ...any) {
	c.logger.Logf(l, format, args...)
}

// submit hands one event to the dispatch stage. A hard stop drops it: an event describes work in
// progress, and a fatal failure gives no promise that a stage still drains its handoff.
func (c *StreamCopyer) submit(e Event) {
	select {
	case c.eventCh <- e:
	case <-c.hardStop:
	}
}

// deliverEvent hands one event to a caller-owned handler. A panic in the handler becomes a
// pipeline error instead of unwinding the dispatch goroutine, which owns channel closing.
func (c *StreamCopyer) deliverEvent(handler EventHandler, e Event) {
	if err := c.protectCall("EventHandler", func() { handler(e) }); err != nil {
		c.setError(fmt.Errorf("event handler failed, %w", err))
	}
}
