package executor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/transfer"
)

// DataArea appends one write's bytes to the local data shards of the member it writes, so that they
// equal the member's data area on Media. It holds no bytes: the Session's buffer keeps what the Media
// accepted until Append has written it, and the Media waits for the scratch disk only when that falls the
// whole buffer behind.
//
// A failed local write is final: every later Append, Sync and Record returns it, and the write to Media
// then counts as one that published nothing. One goroutine at a time uses a DataArea.
type DataArea struct {
	manager  *seriesManager
	seriesID int64
	// mediaID is the member's Media, 0 for a new member until Bind.
	mediaID   int64
	member    int
	params    parity.Params
	directory string
	turnBytes int64

	// recorded is the data-area length when the write began and length the length with its bytes.
	recorded, length int64
	shards           map[int]*dataAreaShard // by shard index, opened by this write
	err              error
	// ahead computes the group that the member's first data shard completes, once this write filled it.
	ahead *parityAhead
}

// dataAreaShard is an open data shard with the turns of its disk.
type dataAreaShard struct {
	file   *parity.DataFile
	stream *transfer.Stream
}

// OpenDataArea opens the local data shards of the member that takes data, once they fit the data-shard
// scratch directory. mediaID is the series' last member, whose recorded data area it continues, or 0 for
// the member that NextMember announced, which Bind names once it is registered. The caller closes it.
func (h *SeriesHold) OpenDataArea(ctx context.Context, mediaID int64) (*DataArea, error) {
	// Only the last data member takes data, and only until it is sealed or lost; a new one follows it.
	state, err := h.manager.exe.loadSeries(ctx, h.seriesID)
	if err != nil {
		return nil, err
	}
	member, recorded := state.lastNumber(), int64(0)
	switch {
	case mediaID == 0 && !state.writing():
		member++
	case mediaID != 0 && state.writing() && state.last.ID == mediaID && !state.last.Profile.Series.Lost:
		recorded = state.last.Profile.Series.DataAreaBytes()
	default:
		return nil, fmt.Errorf("%w, Media %d takes no data in series %d", library.ErrInvalidSeries, mediaID, h.seriesID)
	}
	if err := h.manager.checkMemberSpace(state); err != nil {
		return nil, err
	}

	// Continue the files where the record ends.
	if err := makeSeriesDirectory(state.dataDirectory); err != nil {
		return nil, err
	}
	if err := settleDataArea(state.dataDirectory, state.params, member, recorded); err != nil {
		return nil, err
	}
	return &DataArea{
		manager: h.manager, seriesID: h.seriesID, mediaID: mediaID, member: member, params: state.params,
		directory: state.dataDirectory, turnBytes: state.buffers.Turn, recorded: recorded, length: recorded, shards: make(map[int]*dataAreaShard),
	}, nil
}

// Bind names the Media of a new member once it is registered, which Record needs.
func (a *DataArea) Bind(mediaID int64) { a.mediaID = mediaID }

// Length returns the length of the data area with the bytes appended so far.
func (a *DataArea) Length() int64 { return a.length }

// Recorded returns the length of the data area that the Library records.
func (a *DataArea) Recorded() int64 { return a.recorded }

// Turn returns how much Append is best given at once: a turn of the scratch disk.
func (a *DataArea) Turn() int64 { return a.turnBytes }

// Append writes bytes the Media accepted, in order, each data shard's part of them in one turn of its disk
// that ends with the bytes on the disk. A canceled Job still keeps them.
func (a *DataArea) Append(p []byte) error {
	if capacity := int64(a.params.K) * a.params.ShardSize; int64(len(p)) > capacity-a.length {
		return fmt.Errorf("%w, the data area of member %d is full, capacity=%d bytes", library.ErrInvalidSeries, a.member, capacity)
	}
	for len(p) > 0 && a.err == nil {
		inside := a.length % a.params.ShardSize
		n, err := a.writeShard(int(a.length/a.params.ShardSize)+1, inside, p[:min(int64(len(p)), a.params.ShardSize-inside)])
		if err != nil {
			return a.fail(err)
		}
		a.length += int64(n)
		p = p[n:]
		if a.ahead == nil && a.recorded < a.params.ShardSize && a.length >= a.params.ShardSize {
			a.ahead = a.manager.startAhead(a.seriesID, a.member, int64(a.params.K)*a.params.ShardSize-a.length)
		}
	}
	return a.err
}

func (a *DataArea) writeShard(index int, inside int64, p []byte) (int, error) {
	shard, err := a.shard(index, inside)
	if err != nil {
		return 0, err
	}
	if _, err := shard.stream.Turn(context.Background()); err != nil {
		return 0, err
	}
	defer shard.stream.Release()
	n, err := shard.file.Write(p)
	if err != nil {
		return 0, err
	}
	return n, shard.file.Flush(fileio.Writeback)
}

// Sync makes the local data shards durable.
func (a *DataArea) Sync() error {
	if a.err != nil {
		return a.err
	}
	for _, shard := range a.shards {
		if err := shard.file.Sync(); err != nil {
			return a.fail(err)
		}
	}
	return parity.SyncDirectory(a.directory)
}

// Truncate cuts the data area back to length, at least the recorded one, for bytes the Media did not
// keep. It also works after a failed local write, whose error stays.
func (a *DataArea) Truncate(length int64) error {
	if length < a.recorded || length > a.length {
		return fmt.Errorf("truncate the data area of member %d to %d bytes failed, it holds %d with %d recorded",
			a.member, length, a.length, a.recorded)
	}
	if length < a.params.ShardSize {
		a.ahead.settle(false)
	}
	if err := a.closeFiles(); err != nil {
		return err
	}
	if err := settleDataArea(a.directory, a.params, a.member, length); err != nil {
		return errors.Join(a.err, err)
	}
	a.length = length
	return nil
}

// Record makes the local data shards durable and then records what this write appended as the member's
// next data object at place, sealing the member and starting its group's computation when seal is set.
// Publish the object's files after it.
func (a *DataArea) Record(ctx context.Context, place *entity.SeriesPlace, seal bool) (*library.Media, error) {
	if err := a.Sync(); err != nil {
		return nil, err
	}
	media, err := a.manager.exe.lib.RecordSeriesDataObject(ctx, a.mediaID,
		&entity.SeriesDataObject{Place: place, LengthBytes: a.length - a.recorded}, seal)
	if err != nil {
		return nil, err
	}
	a.recorded = a.length
	a.ahead.settle(a.recorded >= a.params.ShardSize)
	if seal {
		a.manager.start(a.seriesID, false)
	}
	return media, nil
}

// Close closes the files. Bytes that were not recorded are cut when the series is opened again.
func (a *DataArea) Close() error {
	a.ahead.settle(false)
	return a.closeFiles()
}

func (a *DataArea) closeFiles() error {
	var result error
	for index, shard := range a.shards {
		shard.stream.Close()
		result = errors.Join(result, shard.file.Close())
		delete(a.shards, index)
	}
	return result
}

// shard returns the open data shard with this index, which must hold length bytes when it is opened.
func (a *DataArea) shard(index int, length int64) (*dataAreaShard, error) {
	if shard, ok := a.shards[index]; ok {
		return shard, nil
	}
	name := parity.DataShard{Member: a.member, Index: index}
	file, err := parity.OpenDataFile(a.directory, name, length == 0)
	if err != nil {
		return nil, err
	}
	if file.Size() != length {
		return nil, errors.Join(fmt.Errorf("shard %s holds %d bytes, not %d", name.FileName(), file.Size(), length), file.Close())
	}
	// The Tape waits for this disk as it waits for the one that feeds it.
	stream, err := a.manager.exe.diskTurns.Stream(filepath.Join(a.directory, name.FileName()), transfer.TapeFeedWeight, a.turnBytes)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	shard := &dataAreaShard{file: file, stream: stream}
	a.shards[index] = shard
	return shard, nil
}

// fail keeps the first failure. Its cause becomes text, because it passes through the Media's write,
// where a full scratch disk must not look like a full Media.
func (a *DataArea) fail(err error) error {
	if a.err == nil {
		a.err = fmt.Errorf("write the local data shards of member %d failed, %v", a.member, err)
	}
	return a.err
}
