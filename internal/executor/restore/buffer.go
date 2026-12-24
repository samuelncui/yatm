package restore

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/transfer"
)

// copyResult is one finished transfer item waiting for the writer.
type copyResult struct {
	job    *copyJob
	result transfer.Result
}

// copyBuffer is the result path of one Media attempt. It is the engine's results callback: the engine delivers
// a batch of results from one goroutine, the buffer hands that batch to the writer without doing
// any I/O of its own, and the shared writer completes and stages it outside the feed. A failed persistence
// is the writer's terminal error, which stops the run exactly like a caller cancellation: the
// copies already past the read stage are still reported, and the rest keep their PENDING status.
type copyBuffer struct {
	runner *jobRestoreRunner
	writer *executor.ResultWriter[copyResult]
	// failures stops the attempt once copies fail with I/O read errors too many times in a row.
	failures media.ReadFailures
	lock     sync.Mutex
	failure  error
}

// newCopyBuffer opens the result path of one Media attempt with the operator's write limits.
func newCopyBuffer(
	ctx context.Context,
	runner *jobRestoreRunner,
) (*copyBuffer, error) {
	// Persistence survives the operator's stop; the attempt's own context must not cut it short.
	buffer := &copyBuffer{runner: runner}
	writer, err := executor.NewResultWriter(context.WithoutCancel(ctx), buffer.writeBatch)
	if err != nil {
		return nil, err
	}
	buffer.writer = writer
	return buffer, nil
}

// onResults hands one batch of results to the writer. A result that carries an error arrives on its
// own, so failures are classified as they arrive and successes stay in the batch they arrived in.
// A failure showing that a device is gone stops the attempt once its item is recorded: the
// remaining copies stay pending instead of each failing against the lost device.
func (b *copyBuffer) onResults(results []transfer.Result) error {
	// Unopened endpoints cannot provide observations about their frozen candidates.
	batch := make([]copyResult, 0, len(results))
	var stop error
	for _, result := range results {
		job, ok := result.Job.(*copyJob)
		if !ok {
			return fmt.Errorf("restore copy result carries an unknown item")
		}
		if job.Unopened() {
			// A terminal result for an unopened endpoint cannot observe that copy's health.
			result.Err = errors.Join(media.ErrReadUnavailable, result.Err)
		} else if lost := deviceLoss(result); lost != nil && stop == nil {
			stop = fmt.Errorf("restore stopped, a device is unavailable, %w", lost)
		}
		readErr, _ := media.SplitCopyFailure(result)
		if err := b.failures.Observe(result.Job, readErr); err != nil && stop == nil {
			stop = err
		}
		if job.contributes() {
			b.runner.contributed.Add(1)
		}
		batch = append(batch, copyResult{job: job, result: result})
	}

	// Persistence remains independent of execution-order paging.
	if err := b.writer.Enqueue(batch...); err != nil {
		return err
	}
	return stop
}

// deviceLoss returns the item or target error of one result that describes a lost device.
func deviceLoss(result transfer.Result) error {
	if media.IsReadUnavailable(result.Err) {
		return result.Err
	}
	for _, target := range result.Targets {
		if media.IsReadUnavailable(target.Err) {
			return target.Err
		}
	}
	return nil
}

// writeBatch completes and stages one batch of finished items through the runner's transfer path.
// Every item keeps its own outcome: a failed item or a failed completion is recorded as the run's
// error while the rest of the batch is still persisted, so a failed run never loses the results it
// already reported.
func (b *copyBuffer) writeBatch(ctx context.Context, batch []copyResult) error {
	// What a Media added to rebuilds is recorded once for the batch, after the files are durable.
	var failure error
	var added []*copyJob
	for _, item := range batch {
		if item.job.contributes() && copyFailure(item.result) == nil {
			added = append(added, item.job)
			continue
		}
		if _, err := b.store(ctx, item); err != nil && failure == nil {
			failure = err
		}
	}
	if err := b.runner.holdSources(ctx, added); err != nil && failure == nil {
		failure = err
	}
	return failure
}

// store completes and stages one finished item. An item failure is recorded, becomes the attempt's
// first item failure if it is the first, and is returned as itemErr; any other failure is err.
func (b *copyBuffer) store(ctx context.Context, item copyResult) (itemErr, err error) {
	err = b.runner.storeCompletion(ctx, item.job, item.result)
	var local *restoreItemError
	if !errors.As(err, &local) {
		return nil, err
	}
	if recordErr := b.runner.recordItemFailure(ctx, item.job.copy, err); recordErr != nil {
		return nil, errors.Join(err, recordErr)
	}
	b.lock.Lock()
	defer b.lock.Unlock()
	if b.failure == nil {
		b.failure = err
	}
	return err, nil
}

// Close drains the results the attempt accepted, waits for every write, and reports the terminal
// error the runner fails the attempt with.
func (b *copyBuffer) Close() error {
	err := b.writer.Close()
	b.lock.Lock()
	defer b.lock.Unlock()
	return errors.Join(err, b.failure)
}
