package transfer

import (
	"context"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/internal/fileio/signature"
	"github.com/sirupsen/logrus"
)

// prepareResult is one worker's outcome. The worker owns the opened source until release closes,
// which happens when the result is forwarded. That bounds the prepared sources the ordered
// reorder buffer holds to the worker count, while the slots semaphore bounds whole file lifetimes
// (preparation through completion); neither bound implies the other.
type prepareResult struct {
	order   uint64
	job     *writeJob
	release chan struct{}
}

// prepareItem opens the one descriptor an item owns and reads its stored hash through it. That
// descriptor supplies cached metadata and content once; computed cache refresh can follow closure by path.
func (c *StreamCopyer) prepareItem(job *baseJob) *writeJob {
	// Stream sources open only in the serialized transfer lane, never in parallel preparation.
	if job.contentSource != nil {
		if len(job.targets) == 0 && !c.hashPolicy.readsContent() {
			return c.noContentJob(job)
		}
		return newWriteJob(job, nil)
	}

	// An item needs its source when it writes somewhere or hashes content, and a targetless item
	// reads its stored hash only where the policy reuses one.
	needsContent := len(job.targets) > 0 || c.hashPolicy.readsContent()
	cached := c.cacheStats != nil
	reuses := cached && len(job.targets) == 0 && c.hashPolicy.reusesCache()

	// A policy that neither reads content nor uses the cache completes without a source.
	if !needsContent && !reuses {
		return c.noContentJob(job)
	}

	// Only an item that reads content opens a mapping: a reuse-only item reads a stored hash.
	mode := job.readMode
	if !needsContent {
		mode = ReadBuffered
	}
	source, err := c.fs().Open(job.path, mode, job.stat.info)
	if err != nil {
		// A reuse-only item owns its descriptor for the stored hash alone, so a source it cannot
		// open is a cache miss with a warning instead of an item failure.
		if reuses {
			c.cacheStats.recordFailure(job.path, err)
			c.cacheStats.count(cacheMiss)
			if !needsContent {
				return c.noContentJob(job)
			}
		}

		// A source that cannot be opened is an item outcome. The marked job travels to the
		// reporting stage instead of a side channel.
		c.logf(logrus.ErrorLevel, "prepare source failed, source= %q, %+v", job.path, err)
		job.itemError = err
		return newWriteJob(job, nil)
	}

	// Retain ownership until the prepared job takes it, including a cache lookup panic.
	defer func() {
		if source.Reader != nil {
			_ = source.Reader.Close()
		}
	}()

	// Read the source entry once and retain a fresh one, whose other half a refresh keeps. Reuse
	// accounts for misses and warnings; refresh-only reads silently replace unusable entries,
	// preserving that policy's existing diagnostics.
	reused := false
	if reuses {
		entry, hash := c.lookupSignature(source.File, job.path, job)
		job.cachedEntry = entry
		if hash != nil {
			job.setCachedHash(hash)
			reused = true
		}
	} else if cached && c.hashPolicy.refreshesCache() {
		if entry, status, err := c.fs().ReadEntry(source.File, job.stat.info); err == nil && status == signature.Fresh {
			job.cachedEntry = &entry
		}
	}

	// Transfer the descriptor and indexed facts to the content stage.
	wj := newWriteJob(job, source.Reader)
	wj.source = source.File
	if cached {
		wj.sourcePath = job.path
	}
	source.Reader = nil
	if !needsContent && !reused {
		// An item that reused no stored hash has no hash at all and is not a cache hit. Its
		// descriptor still closes with the item, which owns it for its whole lifecycle.
		job.setHash(nil)
		wj.skipContent = true
	}
	return wj
}

// noContentJob settles an item whose policy needs no source content: the copy stage reports it
// without reading anything, and it is neither a cache hit nor a hash this run computed.
func (c *StreamCopyer) noContentJob(job *baseJob) *writeJob {
	job.setHash(nil)
	wj := newWriteJob(job, nil)
	wj.skipContent = true
	return wj
}

// prepare opens the sources of indexed jobs. It never acts on a stop itself: a job the stop
// reached before its source opened is marked and forwarded, so the reporting stage fails it
// instead of dropping it.
func (c *StreamCopyer) prepare(ctx context.Context, indexed <-chan *baseJob) <-chan *writeJob {
	// Bound opened sources through their complete transfer lifetime, independently of data lanes.
	chanLen := 32
	slots := make(chan struct{}, transferLimit)

	// Collect every preparation outcome so skipped jobs can still advance linear ordering.
	completed := make(chan prepareResult, chanLen)
	prepared := make(chan *writeJob, chanLen)
	var workers sync.WaitGroup

	// Prepare source readers with the configured source-device concurrency.
	for idx := 0; idx < min(max(c.fromDevice.threads, 8), transferLimit); idx++ {
		workers.Add(1)
		go c.wrap(func() {
			defer workers.Done()

			// Consume indexed jobs until source exhaustion. A stopped pipeline drains its
			// input, so no accepted item is dropped.
			for {
				// Reserve admission before dequeue so an earlier job cannot wait behind later jobs.
				select {
				case slots <- struct{}{}:
				case <-c.hardStop:
					return
				}
				// An idle reservation owns no job and must return its slot on exhaustion or failure.
				var job *baseJob
				select {
				case next, ok := <-indexed:
					if !ok {
						<-slots
						return
					}
					job = next
				case <-c.hardStop:
					<-slots
					return
				}
				result := prepareResult{order: job.order, release: make(chan struct{})}
				transferred := false
				func() {
					defer func() {
						if !transferred {
							<-slots
						}
					}()
					if c.markUnstarted(ctx, job) {
						result.job = newWriteJob(job, nil)
					} else {
						result.job = c.prepareItem(job)
					}
					result.job.release = func() { <-slots }
					transferred = true
				}()
				if !c.sendPrepareResult(completed, result) {
					return
				}
			}
		})
	}

	// Close preparation outcomes only after every source worker relinquishes ownership.
	go c.wrap(func() {
		workers.Wait()
		close(completed)
	})

	// Preserve request order only where one linear writer requires it.
	go c.wrap(func() {
		defer close(prepared)
		c.forwardPrepared(completed, prepared)
	})
	return prepared
}

func (c *StreamCopyer) sendPrepareResult(completed chan<- prepareResult, result prepareResult) bool {
	select {
	case completed <- result:
	case <-c.hardStop:
		result.finish()
		return false
	}
	select {
	case <-result.release:
		return true
	case <-c.hardStop:
		return false
	}
}

func (result prepareResult) releaseWorker() {
	close(result.release)
}

func (result prepareResult) finish() {
	result.job.finishSource()
	result.job.releaseSlot()
	result.releaseWorker()
}

// forwardPrepared hands prepared readers to the copy stage. A graceful stop keeps
// forwarding, so the copy stage reports every item this stage holds.
func (c *StreamCopyer) forwardPrepared(
	completed <-chan prepareResult,
	prepared chan<- *writeJob,
) {
	// Close readers that remain owned by this stage when a hard stop ends forwarding.
	defer func() {
		for result := range completed {
			result.finish()
		}
	}()

	// Concurrent random devices retain completion-order preparation.
	serial := c.fromDevice.threads == 1 && c.toDevice.threads == 1
	if !c.toDevice.linear && !c.fromDevice.linear && !serial {
		for result := range completed {
			select {
			case prepared <- result.job:
				result.releaseWorker()
			case <-c.hardStop:
				result.finish()
				return
			}
		}
		return
	}

	// A bounded reorder buffer retains the request order for linear and single-threaded devices.
	next := uint64(0)
	pending := make(map[uint64]prepareResult, c.fromDevice.threads)
	defer func() {
		for _, result := range pending {
			result.finish()
		}
	}()
	for {
		select {
		case <-c.hardStop:
			return
		case result, ok := <-completed:
			if !ok {
				if len(pending) != 0 {
					c.setError(fmt.Errorf("ordered preparation ended before request %d", next))
				}
				return
			}
			pending[result.order] = result
		}

		for {
			result, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++
			select {
			case prepared <- result.job:
				result.releaseWorker()
			case <-c.hardStop:
				result.finish()
				return
			}
		}
	}
}
