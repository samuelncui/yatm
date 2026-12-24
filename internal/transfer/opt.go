package transfer

import (
	"fmt"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	// defaultReadBuffer is how many items the engine may hold in its read buffer when the caller does
	// not set one. The read buffer is the backpressure limit of the feed.
	defaultReadBuffer = 4096
	// defaultResultBuffer is how many finished results the engine may hold for delivery before the
	// pipeline that produces them blocks.
	defaultResultBuffer = 256
	// defaultResultBatch is how many results one delivery carries.
	defaultResultBatch = 256
	// defaultResultFlushInterval is how long a successful result may wait for its batch.
	defaultResultFlushInterval = time.Second
	// minResultFlushInterval is the shortest result flush interval the engine accepts.
	minResultFlushInterval = 100 * time.Millisecond
	// defaultBufferMemory is how many content bytes a run outside a Job may buffer; a Job's settings give
	// every other run its part.
	defaultBufferMemory = 512 << 20
)

type option struct {
	fromDevice *deviceOption
	toDevice   *deviceOption

	overwrite           bool
	hashPolicy          HashPolicy
	readBuffer          int
	resultBuffer        int
	resultBatch         int
	resultFlushInterval time.Duration
	bufferMemory        int64
	schedule            DiskSchedule
	sourceWeight        int

	logger       *logrus.Logger
	eventHandler EventHandler

	// wrapFilesystem lets a test substitute file operations around the native ones.
	wrapFilesystem func(transferFilesystem) transferFilesystem
}

func newOption() *option {
	return &option{
		fromDevice:          new(deviceOption),
		toDevice:            new(deviceOption),
		readBuffer:          defaultReadBuffer,
		resultBuffer:        defaultResultBuffer,
		resultBatch:         defaultResultBatch,
		resultFlushInterval: defaultResultFlushInterval,
		bufferMemory:        defaultBufferMemory,
	}
}

// check validates the options and settles their defaults. Every value a caller can get wrong is
// rejected here, which is what makes NewStream report creation errors instead of failing midway
// through a run.
func (o *option) check() error {
	if err := o.fromDevice.check(); err != nil {
		return fmt.Errorf("check source device failed, %w", err)
	}
	if err := o.toDevice.check(); err != nil {
		return fmt.Errorf("check target device failed, %w", err)
	}
	if o.toDevice.readMode != ReadBuffered {
		return fmt.Errorf("read mode is a source option, mode= %s", o.toDevice.readMode)
	}
	if o.readBuffer < 1 {
		return fmt.Errorf("read buffer must be at least one item, items=%d", o.readBuffer)
	}
	if o.resultBuffer < 1 {
		return fmt.Errorf("result buffer must be at least one item, items=%d", o.resultBuffer)
	}
	if o.resultBatch < 1 {
		return fmt.Errorf("result batch must be at least one item, items=%d", o.resultBatch)
	}
	if o.resultFlushInterval < minResultFlushInterval {
		return fmt.Errorf("result flush interval must be at least %s, interval= %s", minResultFlushInterval, o.resultFlushInterval)
	}
	if o.bufferMemory < MinBufferMemory {
		return fmt.Errorf("buffer memory must be at least %d bytes, bytes=%d", MinBufferMemory, o.bufferMemory)
	}
	if err := o.schedule.check(o.bufferMemory); err != nil {
		return err
	}
	if !o.hashPolicy.valid() {
		return fmt.Errorf("unknown hash policy, policy= %s", o.hashPolicy)
	}
	if o.logger == nil {
		o.logger = logrus.StandardLogger()
	}

	return nil
}

// Option configures one run. A repeated value option is last-wins, so a later value replaces an
// earlier one instead of combining with it; SetFromDevice and SetToDevice accumulate, so a second
// device option adjusts the same device description.
type Option func(*option) *option

// SetFromDevice describes the source device of every item.
func SetFromDevice(opts ...DeviceOption) Option {
	return func(o *option) *option {
		for _, opt := range opts {
			if opt == nil {
				continue
			}
			o.fromDevice = opt(o.fromDevice)
		}
		return o
	}
}

// SetToDevice describes the target device of every native output.
func SetToDevice(opts ...DeviceOption) Option {
	return func(o *option) *option {
		for _, opt := range opts {
			if opt == nil {
				continue
			}
			o.toDevice = opt(o.toDevice)
		}
		return o
	}
}

// Overwrite selects whether an existing target file is replaced or refused. It is a run-level
// option and applies to every requested target.
func Overwrite(b bool) Option {
	return func(o *option) *option {
		o.overwrite = b
		return o
	}
}

// WithReadBuffer sets how many items the engine may hold in its read buffer, which is also the feed's
// backpressure limit: Submit blocks while the buffer is full. It defaults to 4096 items.
func WithReadBuffer(items int) Option {
	return func(o *option) *option {
		o.readBuffer = items
		return o
	}
}

// WithResultBuffer sets how many finished results the engine may hold for delivery, which is the
// backpressure limit of the result path: a pipeline stage that produces a result blocks while the
// result buffer is full. A result that carries an error is delivered as soon as it is read, so it
// does not wait for room in a batch. It defaults to 256 items.
func WithResultBuffer(items int) Option {
	return func(o *option) *option {
		o.resultBuffer = items
		return o
	}
}

// WithResultBatch sets how many results one delivery carries: the engine hands the caller's results
// callback at most this many results at a time. It defaults to 256 items.
func WithResultBatch(items int) Option {
	return func(o *option) *option {
		o.resultBatch = items
		return o
	}
}

// WithResultFlushInterval sets how long a successful result may wait for the rest of its batch. It
// defaults to one second and accepts no value below 100ms.
func WithResultFlushInterval(d time.Duration) Option {
	return func(o *option) *option {
		o.resultFlushInterval = d
		return o
	}
}

// WithBufferMemory caps the content bytes the run buffers between reading and its consumers. It defaults
// to defaultBufferMemory.
func WithBufferMemory(bytes int64) Option {
	return func(o *option) *option {
		o.bufferMemory = bytes
		return o
	}
}

// WithDiskSchedule makes the run's file I/O take turns on each disk with every other run of the same
// Scheduler. Without it, files are read and written without waiting for a turn.
func WithDiskSchedule(schedule DiskSchedule) Option {
	return func(o *option) *option {
		o.schedule = schedule
		return o
	}
}

// WithSourceWeight sets the weight of the run's source reads among the streams that wait for a disk's
// turns: 1 by default, and TapeFeedWeight for a run that feeds a Tape.
func WithSourceWeight(weight int) Option {
	return func(o *option) *option {
		o.sourceWeight = weight
		return o
	}
}

// WithHashPolicy sets the content hash policy, which also decides how the stored hash cache is
// read and refreshed. It defaults to HashOff.
func WithHashPolicy(policy HashPolicy) Option {
	return func(o *option) *option {
		o.hashPolicy = policy
		return o
	}
}

// WithLogger sets the run's logger. It defaults to the standard logrus logger.
func WithLogger(logger *logrus.Logger) Option {
	return func(o *option) *option {
		o.logger = logger
		return o
	}
}

// WithEventHandler registers the run's event handler. Repeated options are last-wins, so this
// replaces the handler registered before it, and a nil handler clears the registration
// instead of leaving a handler that fails the run when it is called.
func WithEventHandler(h EventHandler) Option {
	return func(o *option) *option {
		o.eventHandler = h
		return o
	}
}
