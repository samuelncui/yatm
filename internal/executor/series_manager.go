package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// ErrSeriesBusy reports a Media series that another Job writes to.
var ErrSeriesBusy = usertext.With(errors.New("Media series is being written"), "Another Job writes this Media series now. Start again when that Job ends.")

// seriesProgressInterval is how often a wait reports the progress of a computation.
const seriesProgressInterval = time.Second

// seriesManager owns what this process does for Media series: which Job writes to each series and the
// computation of parity shards in the background.
type seriesManager struct {
	exe *Executor
	// ctx ends with the process.
	ctx context.Context
	// freeBytes reads the free space of a directory; tests replace it.
	freeBytes func(string) (int64, error)

	mu     sync.Mutex
	series map[int64]*seriesActivity
}

// seriesActivity is what runs for one series; the manager's lock guards it.
type seriesActivity struct {
	// holder is the Job that writes to the series, 0 for none.
	holder int64
	// computation is the running computation, nil for none. When the last one failed, failed is how far
	// it came and err why.
	computation *seriesComputation
	failed      SeriesProgress
	err         error
	// changed is closed when a group is computed, the next one starts or the computation ends.
	changed chan struct{}
}

func newSeriesManager(ctx context.Context, exe *Executor) *seriesManager {
	return &seriesManager{exe: exe, ctx: ctx, freeBytes: availableBytes, series: make(map[int64]*seriesActivity)}
}

// activity returns the activity of a series. The caller holds mu.
func (m *seriesManager) activity(seriesID int64) *seriesActivity {
	activity, ok := m.series[seriesID]
	if !ok {
		activity = &seriesActivity{changed: make(chan struct{})}
		m.series[seriesID] = activity
	}
	return activity
}

func (a *seriesActivity) notify() {
	close(a.changed)
	a.changed = make(chan struct{})
}

// release ends the holds of a Job whose attempt ends.
func (m *seriesManager) release(jobID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, activity := range m.series {
		if activity.holder == jobID {
			activity.holder = 0
		}
	}
}

// ResumeSeries continues, in the background, the computations of parity shards that the last process
// did not finish. The server calls it once at startup.
func (e *Executor) ResumeSeries(ctx context.Context) error {
	open, err := e.lib.ListOpenSeries(ctx)
	if err != nil {
		return err
	}
	for _, series := range open {
		e.series.start(series.ID, false)
	}
	return nil
}

// SeriesComputation returns the progress of a series' running computation of parity shards, or how far
// the last one came with the error that stopped it. It returns nil when nothing runs or failed.
func (e *Executor) SeriesComputation(seriesID int64) (*SeriesProgress, error) {
	m := e.series
	m.mu.Lock()
	defer m.mu.Unlock()
	activity := m.activity(seriesID)
	var progress SeriesProgress
	switch computation := activity.computation; {
	case activity.err != nil:
		progress = activity.failed
	case computation != nil && computation.group != 0 && !computation.held:
		progress = computation.progress()
	default:
		return nil, nil
	}
	return &progress, activity.err
}

// SeriesScratch returns a Media series' own directories within the data-shard and parity-shard scratch
// directories; each is empty when its scratch directory is not configured.
func (e *Executor) SeriesScratch(seriesID int64) (data, parity string) {
	name := fmt.Sprintf("series-%d", seriesID)
	if root := e.paths.DataShardScratch; root != "" {
		data = filepath.Join(root, name)
	}
	if root := e.paths.ParityShardScratch; root != "" {
		parity = filepath.Join(root, name)
	}
	return data, parity
}

// RemoveSeriesScratch stops a series' computation and removes the series' own directories in the
// configured scratch directories. A series that a Job writes to is ErrSeriesBusy.
func (e *Executor) RemoveSeriesScratch(ctx context.Context, seriesID int64) error {
	e.series.mu.Lock()
	holder := e.series.activity(seriesID).holder
	e.series.mu.Unlock()
	if holder != 0 {
		return fmt.Errorf("%w, series_id=%d job_id=%d", ErrSeriesBusy, seriesID, holder)
	}
	return e.series.removeScratch(ctx, seriesID)
}

func (m *seriesManager) removeScratch(ctx context.Context, seriesID int64) error {
	// A running computation would write its files again.
	m.mu.Lock()
	activity := m.activity(seriesID)
	for activity.computation != nil {
		activity.computation.cancel()
		changed := activity.changed
		m.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
		m.mu.Lock()
	}
	activity.err = nil
	m.mu.Unlock()

	// Remove only the series' own directories; the scratch directories are the operator's.
	dataDirectory, parityDirectory := m.exe.SeriesScratch(seriesID)
	for _, directory := range []string{dataDirectory, parityDirectory} {
		if directory == "" {
			continue
		}
		if err := os.RemoveAll(directory); err != nil {
			return fmt.Errorf("remove Media series scratch failed, path=%q, %w", directory, err)
		}
	}
	return nil
}

// SeriesHold is one Job's exclusive right to write to a Media series, closing it included. It lasts
// until the Job's attempt ends or Release. One goroutine at a time uses a hold.
type SeriesHold struct {
	manager  *seriesManager
	jobID    int64
	seriesID int64
	// Series is the held series, whose parameters never change.
	Series *library.MediaSeries
}

// HoldSeries opens an open series for a running Job and refuses at once while another Job holds it.
//
// Opening settles what an interrupted write or computation left in the scratch directories: it cuts
// the local data shards of a member still writing to their recorded length, deletes those of a next
// member that was never registered and finished files, and starts unfinished computations again. It
// reports a data shard that is now shorter than recorded, missing or cannot be opened, and one that the last
// computation found damaged.
func (e *Executor) HoldSeries(ctx context.Context, jobID, seriesID int64) (_ *SeriesHold, returnErr error) {
	// Only an attempt's end releases a hold that its Job forgets.
	if !e.IsRunning(jobID) {
		return nil, fmt.Errorf("hold Media series failed, job_id=%d, %w", jobID, ErrJobNotRunning)
	}
	m := e.series
	m.mu.Lock()
	activity := m.activity(seriesID)
	if activity.holder != 0 && activity.holder != jobID {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w, series_id=%d job_id=%d", ErrSeriesBusy, seriesID, activity.holder)
	}
	activity.holder = jobID
	computing, stopped := activity.computation != nil, activity.err
	m.mu.Unlock()
	hold := &SeriesHold{manager: m, jobID: jobID, seriesID: seriesID}
	defer func() {
		if returnErr != nil {
			hold.Release()
		}
	}()

	// Damage stays whatever is tried again. Any other failure may be over, as for a disk that is mounted now,
	// and shows again below when it is not.
	var damaged *parity.DamagedShardError
	if errors.As(stopped, &damaged) {
		return nil, fmt.Errorf("open Media series failed, series_id=%d, %w", seriesID, stopped)
	}

	// Settle the member that still takes data; the files of sealed members are final.
	state, err := e.loadSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if state.series.ClosedAtNS != nil {
		return nil, errSeriesClosed(state.series)
	}
	hold.Series = state.series
	if err := state.settleWriting(); err != nil {
		return nil, fmt.Errorf("open Media series failed, series_id=%d, %w", seriesID, err)
	}
	if state.dataDirectory != "" {
		if err := settleDataArea(state.dataDirectory, state.params, state.lastNumber()+1, 0); err != nil {
			return nil, fmt.Errorf("open Media series failed, series_id=%d, %w", seriesID, err)
		}
	}
	if computing {
		return hold, nil
	}

	// Without a computation, whatever is unfinished was interrupted or failed.
	if err := state.clean(); err != nil {
		return nil, err
	}
	if _, _, err := state.pending(state.lastGroup(false)); errors.Is(err, errDataShard) {
		return nil, fmt.Errorf("open Media series failed, series_id=%d, %w", seriesID, err)
	}
	m.start(seriesID, false)
	return hold, nil
}

func errSeriesClosed(series *library.MediaSeries) error {
	return usertext.With(fmt.Errorf("%w, series %d %q is closed", library.ErrInvalidSeries, series.ID, series.Name), "The Media series %q is closed and takes no more Media. To write files, use another series or none.", series.Name)
}

// Release ends the hold before the Job's attempt does. The computation goes on.
func (h *SeriesHold) Release() {
	h.manager.mu.Lock()
	defer h.manager.mu.Unlock()
	if activity := h.manager.activity(h.seriesID); activity.holder == h.jobID {
		activity.holder = 0
	}
}

// NextMember seals the last data member, if it still takes data, and returns the series number of the
// member a FORMAT starts and the parity shards it carries, in parity-area order. The last of them
// belongs to the group that sealing just completed, which Wait waits for.
//
// Before it seals, it refuses without both scratch directories, and once closing has computed a parity shard
// of the groups after the last data member: those are computed without further members, and their data
// shards go.
func (h *SeriesHold) NextMember(ctx context.Context) (int, []parity.ParityShard, error) {
	// Such a shard is on a closing Media or local, or the running computation makes it. A closing that ended
	// without any changed nothing that a further member needs.
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return 0, nil, err
	}
	h.manager.mu.Lock()
	computation := h.manager.activity(h.seriesID).computation
	closing := computation != nil && computation.closing || len(state.members) > state.lastNumber()
	h.manager.mu.Unlock()
	for group := state.lastNumber() + 1; group < state.lastNumber()+state.params.K; group++ {
		for index := 1; index <= state.params.M; index++ {
			_, computed := state.local[parity.ParityShard{Group: group, Index: index}.FileName()]
			closing = closing || computed
		}
	}
	if closing {
		return 0, nil, usertext.With(fmt.Errorf("%w, closing series %d %q has begun: its last parity shards are computed without further data, so it takes no data member any more",
			library.ErrInvalidSeries, h.seriesID, h.Series.Name), "The Media series %q is closing and takes no more files. Use another series or none.", h.Series.Name)
	}
	if err := state.checkScratch(); err != nil {
		return 0, nil, err
	}

	// The next member needs the group that the last one completes.
	if err := h.seal(ctx, state); err != nil {
		return 0, nil, err
	}
	number := state.lastNumber() + 1
	return number, state.params.MemberParity(number), nil
}

// Wait waits until the parity shards of a group are computed and returns at once when they are. It
// starts the computation if none runs and returns its failure. report, when set, receives the progress
// when a group starts and then every second. Canceling ctx ends the wait, not the computation.
func (h *SeriesHold) Wait(ctx context.Context, group int, report func(SeriesProgress)) error {
	m := h.manager
	ticker := time.NewTicker(seriesProgressInterval)
	defer ticker.Stop()
	started := false
	for {
		// Observe the computation before the files, so that no change after them is missed.
		m.mu.Lock()
		activity := m.activity(h.seriesID)
		computing, stopped, changed := activity.computation != nil, activity.err, activity.changed
		m.mu.Unlock()
		state, err := m.exe.loadSeries(ctx, h.seriesID)
		if err != nil {
			return err
		}
		if state.finished(group) {
			return nil
		}
		if !computing {
			switch {
			case m.ctx.Err() != nil:
				return fmt.Errorf("wait for parity group %d failed, the server stops, %w", group, m.ctx.Err())
			case stopped != nil:
				return fmt.Errorf("wait for parity group %d of series %d failed, %w", group, h.seriesID, stopped)
			case started:
				return fmt.Errorf("%w, parity group %d of series %d is not complete", library.ErrInvalidSeries, group, h.seriesID)
			}
			m.start(h.seriesID, false)
			started = true
			continue
		}

		// Report while nothing changes.
		for waiting := true; waiting; {
			if progress, failure := m.exe.SeriesComputation(h.seriesID); progress != nil && failure == nil && report != nil {
				report(*progress)
			}
			select {
			case <-changed:
				waiting = false
			case <-ticker.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// LocalParityShard is a computed parity shard in the scratch directory; Payload reads what the Media
// layer writes.
type LocalParityShard struct {
	*parity.ParityFile
	path      string
	turns     *transfer.Scheduler
	turnBytes int64
	// Record describes the shard for RegisterMember, which needs its place on the member added. It lists
	// the data shards that hold data, each with its coefficient.
	Record *library.ParityShard
	// Header holds the same facts for the shard header, with the identities of the members instead of their
	// Library IDs.
	Header *entity.ParityShardHeader
}

// OpenParityShard opens a local parity shard to write it to the next member, or to a closing Media when
// closing is set, as the shard header then names the closing Media planned for the group's other parity
// shards. The caller closes it.
func (h *SeriesHold) OpenParityShard(ctx context.Context, shard parity.ParityShard, closing bool) (*LocalParityShard, error) {
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return nil, err
	}
	if state.parityDirectory == "" {
		return nil, errParityScratchUnset
	}
	file, err := parity.OpenParityFile(state.parityDirectory, shard)
	if err != nil {
		return nil, err
	}
	record := state.parityShardRecord(shard, file)
	return &LocalParityShard{
		ParityFile: file, path: filepath.Join(state.parityDirectory, shard.FileName()), turns: h.manager.exe.diskTurns, turnBytes: state.buffers.Turn,
		Record: record, Header: state.parityShardHeader(shard, record, closing),
	}, nil
}

// RegisterMember records a Media whose parity area is written as the next member of the series, with
// the parity shards it holds, and deletes their local copies.
func (h *SeriesHold) RegisterMember(ctx context.Context, member *library.Media, shards []*library.ParityShard) (*library.Media, error) {
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return nil, err
	}
	registered, err := h.manager.exe.lib.RegisterSeriesMember(ctx, member, shards)
	if err != nil {
		return nil, err
	}

	// The Media holds the shards now; a copy that stays is deleted when the series opens again.
	for _, shard := range shards {
		name := parity.ParityShard{Group: int(shard.GroupNumber), Index: shard.ShardIndex}.FileName()
		if err := os.Remove(filepath.Join(state.parityDirectory, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			logrus.WithError(err).Warnf("remove a written parity shard failed, series_id=%d shard=%s", h.seriesID, name)
		}
	}
	return registered, nil
}

// Seal seals the last data member, whose DataArea is closed, and starts computing the group it
// completes. Sealing a sealed member changes nothing.
func (h *SeriesHold) Seal(ctx context.Context) error {
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return err
	}
	return h.seal(ctx, state)
}

func (h *SeriesHold) seal(ctx context.Context, state *seriesState) error {
	// The files are final once the member is sealed, so they must match its record before. Files of the
	// recorded length stay as written, which keeps damage detectable.
	if state.writing() {
		if !state.writingSettled() {
			if err := state.settleWriting(); err != nil {
				return fmt.Errorf("seal member %d of series %d failed, %w", state.lastNumber(), h.seriesID, err)
			}
		}
		if _, err := h.manager.exe.lib.SealSeriesMember(ctx, state.last.ID); err != nil {
			return err
		}
	}
	h.manager.start(h.seriesID, false)
	return nil
}

// StartClosing begins to close the series: it seals the last data member and computes, in the
// background, every parity shard no data member carries, with the data shards of later members as
// zeros. It returns what each closing Media r still has to hold at index r−1, empty for one already
// written, in ascending group order; Wait waits for their groups.
func (h *SeriesHold) StartClosing(ctx context.Context) ([][]parity.ParityShard, error) {
	// Refuse before anything changes; only then does the series take no data member any more.
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return nil, err
	}
	if err := state.checkClosable(); err != nil {
		return nil, err
	}
	if err := h.manager.checkClosingSpace(state); err != nil {
		return nil, err
	}
	if err := h.seal(ctx, state); err != nil {
		return nil, err
	}
	h.manager.start(h.seriesID, true)
	return state.closingShards(), nil
}

// Close removes the series' scratch directories once its closing Media hold every parity shard, and then
// records the series as closed. An interruption in between leaves an open series without anything left
// to write, which Close ends again.
func (h *SeriesHold) Close(ctx context.Context) error {
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return err
	}
	if err := state.checkClosable(); err != nil {
		return err
	}
	for r, shards := range state.closingShards() {
		if len(shards) > 0 {
			return fmt.Errorf("%w, closing Media %d of series %d still has %d parity shards to hold", library.ErrInvalidSeries, r+1, h.seriesID, len(shards))
		}
	}
	if err := h.manager.removeScratch(ctx, h.seriesID); err != nil {
		return err
	}
	_, err = h.manager.exe.lib.CloseSeries(ctx, h.seriesID)
	return err
}
