package media

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
)

// TarCapacityOptions contains attempt-local qualified capacity and observation facts.
type TarCapacityOptions struct {
	Initial *tape.CapacitySample
	// Observe runs one query to its native settlement.
	Observe  func(context.Context) (*tape.CapacitySample, error)
	Interval time.Duration
}

type tarCapacityRefusal struct {
	wanted, available uint64
}

func (e *tarCapacityRefusal) Error() string {
	return fmt.Sprintf("tar capacity admission stopped, want=%d have=%d native_bytes quality=estimate", e.wanted, e.available)
}

func (*tarCapacityRefusal) Unwrap() error { return ErrTargetNoSpace }

// tarCapacityBudget owns only cached admission arithmetic and one managed optional observer.
// Its mutex never spans device I/O; only known full WRITE returns advance the sampled prefix.
type tarCapacityBudget struct {
	mu                           sync.Mutex
	options                      TarCapacityOptions
	closure                      uint64
	reservedBytes, returnedBytes uint64
	// limit is the most the last sample admits as reserved bytes plus the closure: its remaining bytes
	// plus the returned prefix it already excludes.
	limit  uint64
	known  bool
	cancel context.CancelFunc
	worker sync.WaitGroup
}

func newTarCapacityBudget(options *TarCapacityOptions, mode tape.RecordMode, compressed *Compression) (*tarCapacityBudget, error) {
	if options == nil {
		return nil, nil
	}
	if options.Interval < 0 || options.Observe != nil && options.Interval == 0 {
		return nil, errors.New("tar capacity requires a valid observation cadence")
	}
	// Reserve both end blocks, the final record's padding and the terminating filemark.
	// Charging up to two additional records is conservative even when the trailer shares a member record.
	recordBytes := uint64(mode.MaximumBytes)
	closureBytes := 1024 + recordBytes - 512
	if compressed != nil {
		// The end blocks' frame, then a padding frame that may run through one more full record.
		closureBytes = compression.Bound(compressed.Stream.Algorithm, 1024) + recordBytes + compression.MinPaddingBytes - 1
	}
	b := &tarCapacityBudget{options: *options, closure: closureBytes}
	if options.Initial != nil {
		b.publish(options.Initial, 0)
	}
	return b, nil
}

func (b *tarCapacityBudget) start() {
	if b == nil || b.options.Observe == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.worker.Add(1)
	go func() {
		defer b.worker.Done()
		ticker := time.NewTicker(b.options.Interval)
		defer ticker.Stop()
		for {
			// Capture only the prefix already known full before this query; overlap remains debited.
			b.mu.Lock()
			snapshot := b.returnedBytes
			b.mu.Unlock()
			sample, err := b.options.Observe(ctx)

			// A missed sample keeps the cached debits and retries on the ordinary cadence. Any other
			// failure has latched the terminal gate of the Tape transport, which reports it through the
			// next device command, so the worker stops. A sample that settles after shutdown began is
			// discarded.
			if ctx.Err() != nil || err != nil && (tape.CleanUnsupported(err) || !tape.CapacityMiss(err)) {
				return
			}
			if err == nil && sample != nil {
				b.publish(sample, snapshot)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (b *tarCapacityBudget) reserve(bytes uint64) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reservedBytes > math.MaxUint64-bytes {
		return errors.New("tar capacity reservation counter overflow")
	}
	total := b.reservedBytes + bytes
	if b.known && total+b.closure > b.limit {
		return &tarCapacityRefusal{wanted: bytes, available: b.available()}
	}
	b.reservedBytes = total
	return nil
}

// available returns the bytes the last sample still admits, or zero beyond it; the caller holds mu.
func (b *tarCapacityBudget) available() uint64 {
	used := b.reservedBytes + b.closure
	if b.limit < used {
		return 0
	}
	return b.limit - used
}

// release returns the unwritten part of an earlier reservation, such as a compression bound above
// the bytes a member actually produced, so that later admissions can use it.
func (b *tarCapacityBudget) release(bytes uint64) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// Only outstanding reservations can be released; accepted bytes stay debited.
	if bytes > b.reservedBytes-b.returnedBytes {
		return errors.New("tar capacity release exceeds outstanding reservations")
	}
	b.reservedBytes -= bytes
	return nil
}

func (b *tarCapacityBudget) returned(bytes uint64) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.returnedBytes += bytes
}

// publish replaces the budget with an absolute sample taken after returned bytes were accepted. WRITEs
// returned during the query stay debited.
func (b *tarCapacityBudget) publish(sample *tape.CapacitySample, returned uint64) bool {
	if sample.RemainingBytes == nil || sample.Quality != tape.CapacityEstimate {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit = *sample.RemainingBytes + returned
	b.known = true
	return true
}

func (b *tarCapacityBudget) stop() {
	if b == nil {
		return
	}
	if b.cancel != nil {
		b.cancel()
	}
	b.worker.Wait()
}
