package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"

	"github.com/sirupsen/logrus"
)

// TapeFeedWeight is the weight of the reads that feed a Tape, and of the writes that a Tape waits for.
// They ask for turns only while their buffer has room or data, so a high weight keeps the Tape streaming
// and leaves the rest of the disk's time to others.
const TapeFeedWeight = 16

// DiskSchedule is how a run's file I/O takes turns on each disk.
type DiskSchedule struct {
	// Scheduler holds the tokens; nil means the run waits for no turns.
	Scheduler *Scheduler
	// TurnBytes is the size of one turn, at most half of the run's buffer memory.
	TurnBytes int64
}

func (s DiskSchedule) check(memory int64) error {
	if s.Scheduler == nil {
		return nil
	}
	if s.TurnBytes < batchSize || s.TurnBytes > memory/2 {
		return fmt.Errorf("disk turn must be from %d bytes to half of the buffer memory, turn=%d memory=%d", batchSize, s.TurnBytes, memory)
	}
	return nil
}

// diskTurns gives the native files of one run their turns: its sources, and the outputs it writes in any
// order. A linear target is written by one lane on a device of its own and needs none.
type diskTurns struct {
	DiskSchedule
	sourceWeight int
	// gather is how much an output collects before it asks for a turn: at most a turn, and little enough
	// that every output of the run can collect at once within half of the buffer memory.
	gather int64
	logger *logrus.Logger
	// ctx ends with the run's hard stop.
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	shared map[string]*sharedTurn // by direction and filesystem device
	logged map[string]struct{}    // keys of the groups in the log
}

func newDiskTurns(c *StreamCopyer) *diskTurns {
	if c.schedule.Scheduler == nil {
		return nil
	}
	s := &diskTurns{
		DiskSchedule: c.schedule, sourceWeight: c.sourceWeight, logger: c.logger,
		gather: max(min(c.schedule.TurnBytes, c.bufferMemory/int64(2*max(c.toDevice.threads, 1))), batchSize),
		shared: make(map[string]*sharedTurn), logged: make(map[string]struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	go func() {
		select {
		case <-c.hardStop:
			s.cancel()
		case <-s.ctx.Done():
		}
	}()
	return s
}

// close ends the run's use of turns once every file has settled.
func (s *diskTurns) close() {
	if s != nil {
		s.cancel()
	}
}

// source returns the turns of one source, or nil when its disk cannot be found, which leaves it
// unscheduled.
func (s *diskTurns) source(path string, info fs.FileInfo) *fileTurn {
	if s == nil || info == nil {
		return nil
	}
	device, ok := fileDevice(info)
	if !ok {
		return nil
	}
	return s.open(path, fmt.Sprintf("read:%d", device), info.Size(), s.sourceWeight)
}

// decodedReadBytes is how much an encoded source reads at once, within one turn, for its decoder.
const decodedReadBytes = 4 << 20

// decoded returns the reader beneath the decoder of an encoded source. It collects the decoder's reads
// into larger ones that join the turn small files share, because an encoded source decodes between its
// reads and must not hold a disk meanwhile.
func (s *diskTurns) decoded(job *writeJob, stop <-chan struct{}) io.ReadCloser {
	if s == nil || job.stat == nil || job.stat.info == nil {
		return job.reader
	}
	device, ok := fileDevice(job.stat.info)
	if !ok {
		return job.reader
	}
	turn := s.open(job.path, fmt.Sprintf("read:%d", device), 0, s.sourceWeight)
	if turn == nil {
		return job.reader
	}
	return &decodedReader{ReadCloser: job.reader, turn: turn, stop: stop, stored: job.stat.info.Size()}
}

// decodedReader reads an encoded source in turns of its disk.
type decodedReader struct {
	io.ReadCloser
	turn   *fileTurn
	stop   <-chan struct{}
	stored int64

	buffer, rest []byte
	err          error
}

func (r *decodedReader) Read(p []byte) (int, error) {
	if len(r.rest) == 0 && r.err == nil {
		r.fill()
	}
	if len(r.rest) == 0 {
		return 0, r.err
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// fill reads the next part of the source; one byte more than the file holds finds its end at once.
func (r *decodedReader) fill() {
	if r.buffer == nil {
		r.buffer = make([]byte, min(r.stored+1, decodedReadBytes))
	}
	if r.err = r.turn.shared.join(r.turn.ctx, r.stop, int64(len(r.buffer))); r.err != nil {
		return
	}
	defer r.turn.shared.leave()
	n, err := io.ReadFull(r.ReadCloser, r.buffer)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	r.rest, r.err = r.buffer[:n], err
}

// output returns the turns of one output, or nil when it takes none. A stopped run can create an output
// of a source it never observed.
func (s *diskTurns) output(spec targetSpec, source *stat) *fileTurn {
	if s == nil || spec.direct || source == nil {
		return nil
	}
	return s.open(spec.path, "write:"+spec.device, source.size, 1)
}

// open returns the turns of one file. A file of at least one turn has its own stream; smaller files
// share one per direction and device, so they keep the run's concurrency and a turn covers several of
// them.
func (s *diskTurns) open(path, device string, size int64, weight int) *fileTurn {
	s.mu.Lock()
	defer s.mu.Unlock()
	if size >= s.TurnBytes {
		stream := s.stream(path, weight)
		if stream == nil {
			return nil
		}
		return &fileTurn{ctx: s.ctx, own: stream}
	}
	shared, ok := s.shared[device]
	if !ok {
		shared = newSharedTurn(s.stream(path, weight))
		s.shared[device] = shared
	}
	if shared == nil {
		return nil
	}
	return &fileTurn{ctx: s.ctx, shared: shared}
}

// stream opens a stream at path and logs its disk group once. The caller holds mu.
func (s *diskTurns) stream(path string, weight int) *Stream {
	stream, err := s.Scheduler.Stream(path, weight, s.TurnBytes)
	if err != nil {
		s.logger.WithError(err).Warnf("file takes no disk turns, path=%q", path)
		return nil
	}
	if _, ok := s.logged[stream.group.Key]; !ok {
		s.logged[stream.group.Key] = struct{}{}
		s.logger.Infof("disk group found, group=%q path=%q", stream.group.Description, path)
	}
	return stream
}

// fileTurn is one file's part in the turns of its disk: through its own stream or a shared one.
type fileTurn struct {
	// ctx ends every wait with the run's hard stop.
	ctx    context.Context
	own    *Stream
	shared *sharedTurn
	// left is what remains of the turn that own holds while a source reads.
	left int64
}

// close ends the file's own stream.
func (t *fileTurn) close() {
	if t != nil && t.own != nil {
		t.own.Close()
	}
}

// write runs an output's write of n collected bytes within a turn.
func (t *fileTurn) write(n int64, write func() error) error {
	if t.shared != nil {
		if err := t.shared.join(t.ctx, nil, n); err != nil {
			return err
		}
		defer t.shared.leave()
		return write()
	}
	if _, err := t.own.Turn(t.ctx); err != nil {
		return errors.Join(errReadAheadPipeline, err)
	}
	defer t.own.Release()
	return write()
}

// release gives up a held turn, for a source with nothing to read now.
func (t *fileTurn) release() {
	if t == nil || t.own == nil {
		return
	}
	t.left = 0
	t.own.Release()
}

// scheduledChunk is nextChunk for a source that takes turns. The source holds a turn only while it reads:
// when its buffers are full it gives the turn up, and it asks again once the next turn can be used in full.
// Whatever else it would wait for, such as room at its consumers, can depend on another file that needs the
// same disk, and a held turn would then stop both for good.
func (t *transfer) scheduledChunk(offset int64) (*chunkBuffer, int, func(), error) {
	// A small file's read joins the turn that the run's small files share.
	turn, order, position := t.turn, t.job.order, t.start+offset
	remaining := t.job.stat.size - offset
	want := int(min(remaining, batchSize))
	if turn.shared != nil {
		want, err := t.ahead.wait(order, position, want, false, t.stop)
		if err != nil {
			return nil, 0, nil, err
		}
		chunk, err := t.ahead.acquire(order, t.stop)
		if err != nil {
			return nil, 0, nil, err
		}
		if err := turn.shared.join(turn.ctx, t.stop, int64(want)); err != nil {
			chunk.release()
			return nil, 0, nil, err
		}
		return chunk, want, turn.shared.leave, nil
	}

	for {
		if turn.left > 0 {
			chunk, want := t.ahead.next(order, position, int(min(int64(want), turn.left)))
			if chunk != nil {
				turn.left -= int64(want)
				return chunk, want, func() {}, nil
			}
			turn.release()
		}

		// Asking while the last turn is still held keeps the source's place among the waiting streams.
		need := min(remaining, turn.own.budget)
		if !t.ahead.hasRoom(order, position, need) {
			turn.release()
			if err := t.ahead.awaitRoom(order, position, need, t.stop); err != nil {
				return nil, 0, nil, err
			}
		}
		budget, err := turn.own.Turn(turn.ctx)
		if err != nil {
			return nil, 0, nil, errors.Join(errReadAheadPipeline, err)
		}
		turn.left = budget
	}
}

// sharedTurn is the turn that a run's small files on one device read or write in together: one of them
// asks for it and the others join until its bytes are spent.
type sharedTurn struct {
	stream *Stream

	mu      sync.Mutex
	left    int64 // of the held turn
	active  int   // reads or writes in the held turn
	waiting int
	held    bool
	asking  bool          // one file waits for the token and alone uses stream
	changed chan struct{} // closed at the next change that a waiting file may act on
}

func newSharedTurn(stream *Stream) *sharedTurn {
	if stream == nil {
		return nil
	}
	return &sharedTurn{stream: stream, changed: make(chan struct{})}
}

// join enters the shared turn with a read or write of n bytes, first waiting for a turn with bytes left;
// leave ends it. ctx ends the wait of every file and stop that of this one.
func (s *sharedTurn) join(ctx context.Context, stop <-chan struct{}, n int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.held || s.left <= 0 {
		// The turn is spent once its files have left it; the first to find it so asks for the next, in
		// one step with the end of the last when that is still held.
		if !s.asking && s.active == 0 {
			s.asking = true
			s.mu.Unlock()
			budget, err := s.stream.Turn(ctx)
			s.mu.Lock()
			s.asking, s.held, s.left = false, err == nil, budget
			s.notify()
			if err != nil {
				return errors.Join(errReadAheadPipeline, err)
			}
			continue
		}

		// Wait for the turn that another file asked for, or for the files of a spent one to leave.
		changed := s.changed
		s.waiting++
		s.mu.Unlock()
		var err error
		select {
		case <-changed:
		case <-stop:
			err = errReadAheadTransfer
		case <-ctx.Done():
			err = errReadAheadPipeline
		}
		s.mu.Lock()
		s.waiting--
		if err != nil {
			s.settle()
			return err
		}
	}
	s.left -= n
	s.active++
	return nil
}

// leave ends one read or write that joined.
func (s *sharedTurn) leave() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.active == 0 && s.waiting > 0 {
		s.notify()
		return
	}
	s.settle()
}

// settle gives up a held turn that no file uses or waits to renew.
func (s *sharedTurn) settle() {
	if s.held && !s.asking && s.active == 0 && s.waiting == 0 {
		s.held, s.left = false, 0
		s.stream.Release()
	}
}

func (s *sharedTurn) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}
