package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/tools"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
)

// SeriesProgress is how far the computation of a Media series' parity shards is.
type SeriesProgress struct {
	// Group is the parity group being computed.
	Group int
	// DoneBytes and TotalBytes count the bytes read and written, over every group left to compute.
	DoneBytes, TotalBytes int64
	// Remaining is estimated from the speed so far and 0 until a speed is known.
	Remaining time.Duration
}

// seriesComputation is one background computation of a series' parity shards. The manager's lock guards
// every field besides done.
type seriesComputation struct {
	cancel context.CancelFunc
	// closing also computes the groups after the last data member; again asks for another look at the
	// series before the computation ends.
	closing, again bool
	// held marks parity shards that are computed ahead and wait for the write that they depend on.
	held bool

	// group is the group being computed, 0 until the first is chosen.
	group     int
	total     int64
	done      atomic.Int64
	startedAt time.Time
}

func (c *seriesComputation) progress() SeriesProgress {
	value := SeriesProgress{Group: c.group, DoneBytes: c.done.Load(), TotalBytes: c.total}
	if value.DoneBytes > 0 {
		value.Remaining = time.Duration(float64(time.Since(c.startedAt)) / float64(value.DoneBytes) * float64(value.TotalBytes-value.DoneBytes))
	}
	return value
}

// start computes, in the background, every group of a series whose data shards are final, one after
// another. A series has one computation at a time: a running one takes the request over.
func (m *seriesManager) start(seriesID int64, closing bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	activity := m.activity(seriesID)
	if current := activity.computation; current != nil {
		current.closing, current.again = current.closing || closing, true
		return
	}
	m.launch(seriesID, &seriesComputation{closing: closing}, nil)
}

// launch runs first, when set, and then computes what is pending while the computation is asked to. The
// caller holds mu, and no computation of the series runs.
func (m *seriesManager) launch(seriesID int64, computation *seriesComputation, first func(ctx context.Context)) {
	if m.ctx.Err() != nil {
		return
	}

	// The computation belongs to the process, not to the Job that asked for it, and shutdown waits for
	// it to stop.
	ctx, cancel := context.WithCancel(m.ctx)
	computation.cancel, computation.startedAt = cancel, time.Now()
	activity := m.activity(seriesID)
	activity.computation, activity.err = computation, nil
	tools.Working()
	go func() {
		defer tools.Done()
		defer cancel()
		if first != nil {
			first(ctx)
			m.mu.Lock()
			computation.held = false
			if !computation.again {
				activity.computation = nil
				activity.notify()
				m.mu.Unlock()
				return
			}
			m.mu.Unlock()
		}
		for {
			err := m.computePending(ctx, seriesID, computation)

			// Ending in the same step as looking for a request leaves none without an answer. A canceled
			// computation starts again at the next opening or restart; a failed one is reported.
			m.mu.Lock()
			if err == nil && computation.again {
				m.mu.Unlock()
				continue
			}
			activity.computation = nil
			if err != nil && ctx.Err() == nil {
				activity.failed, activity.err = computation.progress(), err
				activity.failed.Remaining = 0
				logrus.WithError(err).Errorf("compute parity shards failed, series_id=%d", seriesID)
			}
			activity.notify()
			m.mu.Unlock()
			return
		}
	}()
}

// computePending computes the pending groups of a series one after another until none is left.
func (m *seriesManager) computePending(ctx context.Context, seriesID int64, computation *seriesComputation) error {
	for {
		// Look at the series again for every group, because members are sealed meanwhile.
		m.mu.Lock()
		computation.again = false
		closing := computation.closing
		m.mu.Unlock()
		state, err := m.exe.loadSeries(ctx, seriesID)
		if err != nil {
			return err
		}
		if err := state.clean(); err != nil {
			return err
		}
		groups, missing, err := state.pending(state.lastGroup(closing))
		if len(groups) == 0 {
			m.mu.Lock()
			computation.group = max(computation.group, missing)
			m.mu.Unlock()
			return err
		}

		// Count the work left, and let whoever waits see it and the group just computed.
		m.mu.Lock()
		computation.group, computation.total = groups[0], computation.done.Load()
		for _, group := range groups {
			computation.total += state.computationBytes(group)
		}
		m.activity(seriesID).notify()
		m.mu.Unlock()
		if err := m.computeGroup(ctx, state, groups[0], &computation.done); err != nil {
			return fmt.Errorf("compute parity group %d failed, %w", groups[0], err)
		}
	}
}

// computeGroup writes a group's m parity shards from its local data shards and then deletes those. A
// failure or cancellation deletes nothing but its temporary files.
func (m *seriesManager) computeGroup(ctx context.Context, state *seriesState, group int, done *atomic.Int64) error {
	if err := m.checkComputationSpace(state, group); err != nil {
		return err
	}
	if err := m.encodeGroup(ctx, state, group, done, func() error { return nil }); err != nil {
		return err
	}

	// Only now does no computation need the data shards any more.
	for _, shard := range state.params.GroupData(group) {
		if err := os.Remove(filepath.Join(state.dataDirectory, shard.FileName())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove shard %s failed, %w", shard.FileName(), err)
		}
	}
	return nil
}

// encodeGroup writes a group's m parity shards from its local data shards under temporary names, and gives
// them their final names once settled returns without an error.
func (m *seriesManager) encodeGroup(ctx context.Context, state *seriesState, group int, done *atomic.Int64, settled func() error) (returnErr error) {
	// Open the data shards that hold data, in position order; the others count as zeros.
	var closers []io.Closer
	defer func() {
		for _, closer := range closers {
			returnErr = errors.Join(returnErr, closer.Close())
		}
	}()
	shards := state.params.GroupData(group)
	sources := make([]parity.ShardReader, len(shards))
	for position, shard := range shards {
		if state.validLength(shard) == 0 {
			continue
		}
		file, err := state.openDataShard(shard)
		if err != nil {
			return err
		}
		closers = append(closers, file)
		stream, err := m.exe.diskTurns.Stream(filepath.Join(state.dataDirectory, shard.FileName()), 1, state.buffers.Turn)
		if err != nil {
			return err
		}
		defer stream.Close()
		sources[position] = &dataShardReader{DataFile: file, turns: shardTurns{ctx: ctx, stream: stream, done: done}}
	}

	// Create the parity shards under temporary names.
	if err := makeSeriesDirectory(state.parityDirectory); err != nil {
		return err
	}
	outputs := make([]*parity.ParityFileWriter, 0, state.params.M)
	defer func() {
		for _, output := range outputs {
			returnErr = errors.Join(returnErr, output.Discard())
		}
	}()
	sinks := make([]io.Writer, 0, state.params.M)
	for index := 1; index <= state.params.M; index++ {
		shard := parity.ParityShard{Group: group, Index: index}
		output, err := parity.CreateParityFile(state.parityDirectory, shard)
		if err != nil {
			return err
		}
		outputs = append(outputs, output)
		stream, err := m.exe.diskTurns.Stream(filepath.Join(state.parityDirectory, shard.FileName()), 1, state.buffers.Turn)
		if err != nil {
			return err
		}
		defer stream.Close()
		sinks = append(sinks, &parityShardWriter{ParityFileWriter: output, turns: shardTurns{ctx: ctx, stream: stream, done: done}})
	}

	// Compute window by window, each window of one file within one turn of its disk.
	logrus.Infof("compute parity shards, series_id=%d group=%d payload_bytes=%d", state.series.ID, group, state.payloadLength(group))
	startedAt := time.Now()
	if _, err := state.coder.EncodeGroup(ctx, sources, sinks, int(state.buffers.Window(state.params.M))); err != nil {
		return err
	}
	logrus.Infof("parity shards computed, series_id=%d group=%d elapsed=%s", state.series.ID, group, time.Since(startedAt))
	if err := settled(); err != nil {
		return err
	}
	for _, output := range outputs {
		if err := output.Commit(state.source(group)); err != nil {
			return err
		}
	}
	return nil
}

// makeSeriesDirectory creates a series' own directory. The scratch directory above it must exist: a
// missing one may be a disk that is not mounted, which its mount point must not replace.
func makeSeriesDirectory(directory string) error {
	err := os.Mkdir(directory, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create the series' scratch directory failed, %w", err)
	}
	return parity.SyncDirectory(filepath.Dir(directory))
}

// shardTurns does the I/O of one shard file in turns of its disk and counts its bytes.
type shardTurns struct {
	ctx    context.Context
	stream *transfer.Stream
	done   *atomic.Int64
}

// run does one window of I/O in one turn.
func (t shardTurns) run(io func() (int, error)) (int, error) {
	if _, err := t.stream.Turn(t.ctx); err != nil {
		return 0, err
	}
	defer t.stream.Release()
	n, err := io()
	t.done.Add(int64(n))
	return n, err
}

type dataShardReader struct {
	*parity.DataFile
	turns shardTurns
}

func (r *dataShardReader) ReadAt(p []byte, off int64) (int, error) {
	return r.turns.run(func() (int, error) {
		n, err := r.DataFile.ReadAt(p, off)
		if err != nil {
			err = fmt.Errorf("%w, %w", errDataShard, err)
		}
		return n, err
	})
}

type parityShardWriter struct {
	*parity.ParityFileWriter
	turns shardTurns
}

func (w *parityShardWriter) Write(p []byte) (int, error) {
	return w.turns.run(func() (int, error) {
		return w.WriteThen(p, func() error { return w.Flush(fileio.Writeback) })
	})
}
