package executor

import (
	"errors"
	"fmt"
	"os"

	"github.com/samuelncui/godf"
	"github.com/samuelncui/yatm/internal/usertext"
)

var (
	// errScratchSpace refuses a step whose files do not fit its scratch directory.
	errScratchSpace = usertext.With(errors.New("not enough free space in a scratch directory"), "The scratch directory does not have sufficient free space. Free space on its disk. Then start again.")

	errDataScratchUnset   = usertext.With(errors.New("the data-shard scratch directory is not configured, set paths.data_shard_scratch in config.yaml"), "The data-shard scratch directory is not configured. Set paths.data_shard_scratch in config.yaml. Then restart the service.")
	errParityScratchUnset = usertext.With(errors.New("the parity-shard scratch directory is not configured, set paths.parity_shard_scratch in config.yaml"), "The parity-shard scratch directory is not configured. Set paths.parity_shard_scratch in config.yaml. Then restart the service.")
)

// checkScratch refuses a step that needs both scratch directories unless both are configured and exist.
func (s *seriesState) checkScratch() error {
	switch {
	case s.dataRoot == "":
		return errDataScratchUnset
	case s.parityRoot == "":
		return errParityScratchUnset
	}
	for _, directory := range []string{s.dataRoot, s.parityRoot} {
		info, err := os.Stat(directory)
		if err == nil && !info.IsDir() {
			err = fmt.Errorf("%s is not a directory", directory)
		}
		if err != nil {
			return usertext.With(fmt.Errorf("read a scratch directory failed, %w", err), "YATM cannot use the scratch directory %q. Make sure that it exists and that its disk is mounted.", directory)
		}
	}
	return nil
}

// checkSpace refuses to write need bytes to a scratch directory without the free space for them.
func (m *seriesManager) checkSpace(directory string, need int64) error {
	free, err := m.freeBytes(directory)
	if err != nil {
		return fmt.Errorf("read the free space of scratch directory %s failed, %w", directory, err)
	}
	if need > free {
		return fmt.Errorf("%w, directory=%s needed=%d free=%d bytes", errScratchSpace, directory, need, free)
	}
	return nil
}

// UseFreeBytes replaces how the free space of a scratch directory is read. Tests use it.
func (e *Executor) UseFreeBytes(read func(directory string) (int64, error)) {
	e.series.freeBytes = read
}

// availableBytes returns the bytes the filesystem of path still takes.
func availableBytes(path string) (int64, error) {
	usage, err := godf.NewDiskUsage(path)
	if err != nil {
		return 0, err
	}
	return usage.Available(), nil
}

// checkMemberSpace refuses a member write whose data area can outgrow the data-shard directory: the
// rest of a writing member's data area, or all of a new member's.
func (m *seriesManager) checkMemberSpace(state *seriesState) error {
	if err := state.checkScratch(); err != nil {
		return err
	}
	need := int64(state.params.K) * state.params.ShardSize
	if state.writing() {
		need -= state.last.Profile.GetSeries().DataAreaBytes()
	}
	return m.checkSpace(state.dataRoot, need)
}

// checkComputationSpace refuses to compute a group whose parity shards do not fit.
func (m *seriesManager) checkComputationSpace(state *seriesState, group int) error {
	if state.parityRoot == "" {
		return errParityScratchUnset
	}
	return m.checkSpace(state.parityRoot, int64(state.params.M)*state.payloadLength(group))
}

// checkAheadSpace refuses to compute a group while the member that completes it is written, unless its
// parity shards fit beside the rest of the member's data area.
func (m *seriesManager) checkAheadSpace(state *seriesState, group int, rest int64) error {
	need := int64(state.params.M) * state.payloadLength(group)
	shared, err := sameFilesystem(state.dataRoot, state.parityRoot)
	if err != nil {
		return err
	}
	if shared {
		need += rest
	}
	return m.checkSpace(state.parityRoot, need)
}

// checkClosingSpace refuses to close a series whose remaining parity shards do not fit. The groups are
// computed one after another, so on one filesystem the data shards of each make room for the next.
func (m *seriesManager) checkClosingSpace(state *seriesState) error {
	if err := state.checkScratch(); err != nil {
		return err
	}
	shared, err := sameFilesystem(state.dataRoot, state.parityRoot)
	if err != nil {
		return err
	}

	return m.checkSpace(state.parityRoot, state.closingBytes(shared))
}

// closingBytes returns the free space the parity-shard directory needs to compute every parity shard
// that is not computed yet, with the data shards on the same filesystem when shared is set: the most by
// which the parity shards written at any time exceed the data shards deleted before.
func (s *seriesState) closingBytes(shared bool) int64 {
	var need, written, freed int64
	for group := 1; group <= s.lastGroup(true); group++ {
		if s.computed(group) {
			continue
		}
		written += int64(s.params.M) * s.payloadLength(group)
		need = max(need, written-freed)
		if !shared {
			continue
		}
		for _, shard := range s.params.GroupData(group) {
			freed += s.validLength(shard)
		}
	}
	return need
}

// sameFilesystem reports whether two scratch directories share their free space.
func sameFilesystem(left, right string) (bool, error) {
	var devices [2]uint64
	for index, path := range []string{left, right} {
		info, err := os.Stat(path)
		if err != nil {
			return false, fmt.Errorf("read scratch directory failed, %w", err)
		}
		native, ok := nativeStat(info)
		if !ok {
			return left == right, nil
		}
		devices[index] = native.device
	}
	return devices[0] == devices[1], nil
}
