package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
)

// SeriesView is what a Media series can be read from at one moment: its Library records and the shards
// in its scratch directories. It holds nothing: a Job that writes to the series may meanwhile move a
// shard from a scratch directory to Media, whose opening then fails with fs.ErrNotExist.
type SeriesView struct {
	exe    *Executor
	state  *seriesState
	shards map[int64][]*library.ParityShard // the recorded parity shards by group
}

// ViewSeries reads what a series can be read from now.
func (e *Executor) ViewSeries(ctx context.Context, seriesID int64) (*SeriesView, error) {
	state, err := e.loadSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}

	// Reading the parity shards after the scratch directories misses none that moves to Media.
	shards, err := e.lib.ListParityShards(ctx, library.ParityShardFilter{SeriesID: seriesID})
	if err != nil {
		return nil, err
	}
	view := &SeriesView{exe: e, state: state, shards: make(map[int64][]*library.ParityShard)}
	for _, shard := range shards {
		view.shards[shard.GroupNumber] = append(view.shards[shard.GroupNumber], shard)
	}
	return view, nil
}

// Params returns the coding parameters of the series.
func (v *SeriesView) Params() parity.Params { return v.state.params }

// Member returns the member with a series number, nil without one.
func (v *SeriesView) Member(number int64) *library.Media { return v.state.members[int(number)] }

// Parity returns the parity shards that exist of a group. One that no Media holds yet has no Media ID
// and place; LocalParity tells which ones the scratch directory holds.
func (v *SeriesView) Parity(group int64) []*library.ParityShard {
	shards := v.shards[group]
	for index := 1; index <= v.state.params.M; index++ {
		shard := parity.ParityShard{Group: int(group), Index: index}
		recorded := false
		for _, written := range v.shards[group] {
			recorded = recorded || written.ShardIndex == index
		}
		if recorded || !v.LocalParity(shard) {
			continue
		}
		shards = append(shards[:len(shards):len(shards)], &library.ParityShard{SeriesID: v.state.series.ID, GroupNumber: group,
			ShardIndex: index, PayloadBytes: v.state.payloadLength(int(group)), DataShards: v.state.groupData(shard)})
	}
	return shards
}

// LocalData reports whether the data-shard scratch directory holds a data shard.
func (v *SeriesView) LocalData(shard parity.DataShard) bool {
	_, ok := v.state.local[shard.FileName()]
	return ok
}

// LocalParity reports whether the parity-shard scratch directory holds a complete parity shard.
func (v *SeriesView) LocalParity(shard parity.ParityShard) bool {
	_, ok := v.state.local[shard.FileName()]
	return ok
}

// OpenData opens a local data shard, which must hold at least its recorded length.
func (v *SeriesView) OpenData(ctx context.Context, shard parity.DataShard) (*ScratchReader, error) {
	directory := v.state.dataDirectory
	open := func() (scratchFile, error) {
		file, err := parity.OpenDataFile(directory, shard, false)
		if err != nil {
			return nil, err
		}
		if want := v.state.validLength(shard); file.Size() < want {
			return nil, errors.Join(fmt.Errorf("shard %s holds %d bytes and %d are recorded", shard.FileName(), file.Size(), want), file.Close())
		}
		return file, nil
	}
	reader, err := v.exe.openScratch(ctx, filepath.Join(directory, shard.FileName()), v.state.buffers.Turn, open)
	if err == nil && v.state.writing() && shard.Member == v.state.lastNumber() {
		reader.reopen = open
	}
	return reader, err
}

// OpenParity opens a local parity shard, whose bytes are its payload.
func (v *SeriesView) OpenParity(ctx context.Context, shard parity.ParityShard) (*ScratchReader, error) {
	directory := v.state.parityDirectory
	return v.exe.openScratch(ctx, filepath.Join(directory, shard.FileName()), v.state.buffers.Turn, func() (scratchFile, error) {
		file, err := parity.OpenParityFile(directory, shard)
		if err != nil {
			return nil, err
		}
		return file, nil
	})
}

// scratchFile is an open file of a scratch directory.
type scratchFile interface {
	ReadAt(p []byte, off int64) (int, error)
	Close() error
}

// ScratchReader reads a file of a scratch directory, each ReadAt within one turn of its disk. One
// goroutine at a time uses it.
type ScratchReader struct {
	file  scratchFile
	turns shardTurns
	// reopen, when set, opens the file again: that of a member another Job may still be writing.
	reopen func() (scratchFile, error)
}

func (e *Executor) openScratch(ctx context.Context, path string, turnBytes int64, open func() (scratchFile, error)) (*ScratchReader, error) {
	file, err := open()
	if err != nil {
		return nil, err
	}
	stream, err := e.diskTurns.Stream(path, 1, turnBytes)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return &ScratchReader{file: file, turns: shardTurns{ctx: ctx, stream: stream, done: new(atomic.Int64)}}, nil
}

func (r *ScratchReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.turns.run(func() (int, error) { return r.file.ReadAt(p, off) })
	var damaged *parity.DamagedShardError
	if r.reopen == nil || !errors.As(err, &damaged) {
		return n, err
	}

	// The last block may have grown since the file was opened, which moved its CRC32C.
	file, err := r.reopen()
	if err != nil {
		return 0, err
	}
	if err := r.file.Close(); err != nil {
		return 0, errors.Join(err, file.Close())
	}
	r.file = file
	return r.turns.run(func() (int, error) { return r.file.ReadAt(p, off) })
}

func (r *ScratchReader) Close() error {
	r.turns.stream.Close()
	return r.file.Close()
}

// RestoreScratch returns the directory that holds the intermediate results of a Restore Job, empty when the
// parity-shard scratch directory is not configured. It may not exist.
func (e *Executor) RestoreScratch(jobID int64) string {
	if e.paths.ParityShardScratch == "" {
		return ""
	}
	return filepath.Join(e.paths.ParityShardScratch, fmt.Sprintf("restore-%d", jobID))
}

// OpenRestoreScratch returns the directory for the intermediate results of a Restore Job, which it creates
// once the parity-shard scratch directory takes need more bytes.
func (e *Executor) OpenRestoreScratch(jobID, need int64) (string, error) {
	directory := e.RestoreScratch(jobID)
	if directory == "" {
		return "", errParityScratchUnset
	}
	if err := e.series.checkSpace(filepath.Dir(directory), need); err != nil {
		return "", err
	}
	return directory, makeSeriesDirectory(directory)
}

// OpenRestoreResult opens an intermediate result of a Restore Job.
func (e *Executor) OpenRestoreResult(ctx context.Context, jobID int64, name string) (*ScratchReader, error) {
	settings, err := e.settings.Job.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Job Settings failed, %w", err)
	}
	path, turnBytes := filepath.Join(e.RestoreScratch(jobID), name), NewBuffers(settings.GetExecution()).Turn
	return e.openScratch(ctx, path, turnBytes, func() (scratchFile, error) {
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return file, nil
	})
}

// RemoveRestoreScratch removes the intermediate results of a Restore Job.
func (e *Executor) RemoveRestoreScratch(jobID int64) error {
	directory := e.RestoreScratch(jobID)
	if directory == "" {
		return nil
	}
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("remove the intermediate results of a Restore failed, job_id=%d, %w", jobID, err)
	}
	return nil
}
