package executor

import (
	"context"
	"errors"
	"sync"

	"github.com/samuelncui/yatm/internal/parity"
	"github.com/sirupsen/logrus"
)

// errAheadDropped ends the computation ahead of a write that did not keep what it was computed from.
var errAheadDropped = errors.New("the write did not keep the data shard")

// parityAhead is the computation of the group that a member completes, begun while the member is still
// written: the group needs only the member's first data shard, which is full long before the write ends. The
// parity shards keep their temporary names until settle says what became of the write, so that whatever ends
// it early leaves nothing behind.
type parityAhead struct {
	once    sync.Once
	settled chan struct{}
	kept    bool
	cancel  context.CancelFunc
}

// settle ends the wait of the parity shards: kept once the Library records the data shard they were computed
// from, dropped when the write leaves less of it. Only the first call counts, and a nil one has nothing to end.
func (a *parityAhead) settle(kept bool) {
	if a == nil {
		return
	}
	a.once.Do(func() {
		a.kept = kept
		close(a.settled)
		if !kept {
			a.cancel()
		}
	})
}

// startAhead begins to compute the group that a member completes once its first data shard is full. rest is
// what the member's data area can still grow by. It returns nil when a computation of the series runs.
//
// It is an optimization: whatever keeps it from ending leaves the group to the computation that sealing the
// member starts, which also reports what is wrong.
func (m *seriesManager) startAhead(seriesID int64, member int, rest int64) *parityAhead {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.activity(seriesID).computation != nil || m.ctx.Err() != nil {
		return nil
	}
	computation := new(seriesComputation)
	wait, cancel := context.WithCancel(m.ctx)
	ahead := &parityAhead{settled: make(chan struct{}), cancel: cancel}
	m.launch(seriesID, computation, func(ctx context.Context) {
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		if err := m.computeAhead(wait, seriesID, member, rest, computation, ahead); err != nil && wait.Err() == nil {
			logrus.WithError(err).Warnf("compute parity shards ahead failed, series_id=%d group=%d", seriesID, member)
		}
	})
	return ahead
}

// computeAhead computes the group while the member's data area grows, and waits for the write.
func (m *seriesManager) computeAhead(ctx context.Context, seriesID int64, member int, rest int64, computation *seriesComputation, ahead *parityAhead) error {
	// The Library does not record the data shard yet, and maybe not even the member.
	state, err := m.exe.loadSeries(ctx, seriesID)
	if err != nil {
		return err
	}
	state.full = parity.DataShard{Member: member, Index: 1}
	if err := m.checkAheadSpace(state, member, rest); err != nil {
		return err
	}
	m.mu.Lock()
	computation.group, computation.total = member, state.computationBytes(member)
	m.activity(seriesID).notify()
	m.mu.Unlock()
	return m.encodeGroup(ctx, state, member, &computation.done, func() error {
		m.mu.Lock()
		computation.held = true
		m.mu.Unlock()
		select {
		case <-ahead.settled:
		case <-ctx.Done():
			return ctx.Err()
		}
		if !ahead.kept {
			return errAheadDropped
		}
		return nil
	})
}
