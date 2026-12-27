package executor

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/minio/sha256-simd"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
)

// errDataShard marks a parity group whose local data shards cannot be read as they were written. The
// parity shards need every one of them, so the group waits until they can.
var errDataShard = errors.New("a local data shard cannot be used")

// parityGroupState is where the parity shards of one parity group are.
type parityGroupState int

const (
	// parityGroupOnMedia has every parity shard recorded on Media.
	parityGroupOnMedia parityGroupState = iota + 1
	// parityGroupComputed has every parity shard on Media or local.
	parityGroupComputed
	// parityGroupComputable has its data shards local.
	parityGroupComputable
	// parityGroupMissing lacks a local data shard it needs.
	parityGroupMissing
)

// seriesState is what the Library records about a Media series and which files its scratch directories
// hold at one moment. What remains to compute follows from both and is stored nowhere.
type seriesState struct {
	series *library.MediaSeries
	params parity.Params
	coder  *parity.Coder
	// members are the members by series number; last is the last one with a data area, nil without one.
	members map[int]*library.Media
	last    *library.Media
	// onMedia holds the parity shards recorded on Media.
	onMedia map[parity.ParityShard]struct{}

	// dataRoot and parityRoot are the configured scratch directories, empty when not configured, and
	// dataDirectory and parityDirectory the series' own directories in them.
	dataRoot, parityRoot           string
	dataDirectory, parityDirectory string
	// local holds the names of the files in the series' directories, without the stale ones: parity shards
	// computed from other data than the Library records now, as it does after an older backup was imported.
	local, stale map[string]struct{}
	// buffers divides the buffer memory of a write to the series' members.
	buffers Buffers

	// full, when set, is a data shard that counts as full although the Library does not record it yet.
	full parity.DataShard
}

// loadSeries reads the state of a series. The files are listed before the records are read, because a parity
// shard that moves to a member is recorded there before its local file is deleted: read the other way
// round, a shard that moves meanwhile would be at neither place.
func (e *Executor) loadSeries(ctx context.Context, seriesID int64) (*seriesState, error) {
	// List the shard files; data and parity shards never share a name, so one set holds both.
	settings, err := e.settings.Job.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("read Job Settings failed, %w", err)
	}
	state := &seriesState{
		local: make(map[string]struct{}), stale: make(map[string]struct{}), buffers: NewBuffers(settings.GetExecution()),
		dataRoot: e.paths.DataShardScratch, parityRoot: e.paths.ParityShardScratch,
	}
	state.dataDirectory, state.parityDirectory = e.SeriesScratch(seriesID)
	for _, directory := range []string{state.dataDirectory, state.parityDirectory} {
		if directory == "" {
			continue
		}
		entries, err := os.ReadDir(directory)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("list Media series scratch failed, %w", err)
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() {
				state.local[entry.Name()] = struct{}{}
			}
		}
	}

	// Read the series' records.
	if state.series, err = e.lib.GetSeries(ctx, seriesID); err != nil {
		return nil, err
	}
	members, err := e.lib.ListSeriesMembers(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	shards, err := e.lib.ListParityShards(ctx, library.ParityShardFilter{SeriesID: seriesID})
	if err != nil {
		return nil, err
	}
	state.params, state.last = state.series.Params(), library.LastDataMember(members)
	if state.coder, err = parity.NewCoder(state.params.K, state.params.M); err != nil {
		return nil, err
	}
	state.members = make(map[int]*library.Media, len(members))
	for _, member := range members {
		state.members[int(*member.SeriesNumber)] = member
	}
	state.onMedia = make(map[parity.ParityShard]struct{}, len(shards))
	for _, shard := range shards {
		state.onMedia[parity.ParityShard{Group: int(shard.GroupNumber), Index: shard.ShardIndex}] = struct{}{}
	}
	state.setStaleApart()
	return state, nil
}

// setStaleApart takes the parity shards of other data out of the local files, up to those of the member that comes
// after the last one. One that cannot be read stays, and whoever opens it reports why.
func (s *seriesState) setStaleApart() {
	for group := 1; group <= s.lastNumber()+s.params.K; group++ {
		source := s.source(group)
		for index := 1; index <= s.params.M; index++ {
			shard := parity.ParityShard{Group: group, Index: index}
			if _, ok := s.local[shard.FileName()]; !ok {
				continue
			}
			file, err := parity.OpenParityFile(s.parityDirectory, shard)
			if err != nil {
				continue
			}
			if file.Close(); file.Source() != source {
				delete(s.local, shard.FileName())
				s.stale[shard.FileName()] = struct{}{}
			}
		}
	}
}

// source names the data that the parity shards of a group are computed from by the lengths of its data shards.
// A member's data area only grows until it is sealed, so other data has other lengths, except a whole member that is
// written again: its groups are found stale before, while the Library records no such member.
func (s *seriesState) source(group int) [sha256.Size]byte {
	var lengths []byte
	for _, shard := range s.params.GroupData(group) {
		lengths = binary.LittleEndian.AppendUint64(lengths, uint64(s.validLength(shard)))
	}
	return sha256.Sum256(lengths)
}

// lastNumber returns the series number of the last data member, 0 without one.
func (s *seriesState) lastNumber() int {
	if s.last == nil {
		return 0
	}
	return int(*s.last.SeriesNumber)
}

// writing reports whether the last data member still takes data.
func (s *seriesState) writing() bool {
	return s.last != nil && s.last.Profile.GetSeries().GetWriteState() == entity.SeriesWriteState_SERIES_WRITE_STATE_WRITING
}

// lastGroup returns the last parity group to compute: the one the last sealed member completes, or, when
// the series closes, the last one with a data shard on a member.
func (s *seriesState) lastGroup(closing bool) int {
	switch {
	case closing && s.last != nil:
		return s.lastNumber() + s.params.K - 1
	case s.writing():
		return s.lastNumber() - 1
	default:
		return s.lastNumber()
	}
}

// validLength returns the bytes of a data shard that hold data; the rest, and every data shard before
// member 1 or after the last data member, counts as zeros.
func (s *seriesState) validLength(shard parity.DataShard) int64 {
	if shard.Member > 0 && shard == s.full {
		return s.params.ShardSize
	}
	member := s.members[shard.Member]
	if member == nil {
		return 0
	}
	return s.params.ShardLength(member.Profile.GetSeries().DataAreaBytes(), shard.Index)
}

// checkClosable refuses to close a series that is closed or has no data to protect.
func (s *seriesState) checkClosable() error {
	if s.series.ClosedAtNS != nil {
		return errSeriesClosed(s.series)
	}
	if s.last == nil {
		return usertext.With(fmt.Errorf("%w, series %d %q has no data member to protect", library.ErrInvalidSeries, s.series.ID, s.series.Name), "The Media series %q has no data to protect. Archive files to the series before you close it.", s.series.Name)
	}
	return nil
}

// closingShards returns, for each closing Media r at index r−1, the parity shards it still has to hold
// when the series closes after its last data member. Closing Media written earlier stay as they are.
func (s *seriesState) closingShards() [][]parity.ParityShard {
	media := s.params.Closing(s.lastNumber())
	for r, shards := range media {
		remaining := shards[:0]
		for _, shard := range shards {
			if _, ok := s.onMedia[shard]; !ok {
				remaining = append(remaining, shard)
			}
		}
		media[r] = remaining
	}
	return media
}

// payloadLength returns the length of each parity shard of a group: its longest data shard's.
func (s *seriesState) payloadLength(group int) int64 {
	var length int64
	for _, shard := range s.params.GroupData(group) {
		length = max(length, s.validLength(shard))
	}
	return length
}

// computationBytes returns the bytes that computing a group reads and writes.
func (s *seriesState) computationBytes(group int) int64 {
	total := int64(s.params.M) * s.payloadLength(group)
	for _, shard := range s.params.GroupData(group) {
		total += s.validLength(shard)
	}
	return total
}

// group decides where a parity group's parity shards are. The error of parityGroupMissing says what is
// missing; the other states have none.
func (s *seriesState) group(group int) (parityGroupState, error) {
	// Parity shards on Media and complete local ones need no computation.
	written, present := 0, 0
	for index := 1; index <= s.params.M; index++ {
		shard := parity.ParityShard{Group: group, Index: index}
		if _, ok := s.onMedia[shard]; ok {
			written++
			present++
		} else if _, ok := s.local[shard.FileName()]; ok {
			present++
		}
	}
	switch {
	case written == s.params.M:
		return parityGroupOnMedia, nil
	case present == s.params.M:
		return parityGroupComputed, nil
	}

	// The computation needs every data shard with data, in full.
	for _, shard := range s.params.GroupData(group) {
		if s.validLength(shard) == 0 {
			continue
		}
		file, err := s.openDataShard(shard)
		if err != nil {
			return parityGroupMissing, err
		}
		if err := file.Close(); err != nil {
			return parityGroupMissing, fmt.Errorf("close shard %s failed, %w", shard.FileName(), err)
		}
	}
	return parityGroupComputable, nil
}

// computed reports whether a group needs no computation.
func (s *seriesState) computed(group int) bool {
	state, _ := s.group(group)
	return state == parityGroupOnMedia || state == parityGroupComputed
}

// finished reports whether a group is computed and its data shards are deleted, so that their space is free.
func (s *seriesState) finished(group int) bool {
	return s.computed(group) && !slices.ContainsFunc(s.params.GroupData(group), func(shard parity.DataShard) bool {
		_, ok := s.local[shard.FileName()]
		return ok
	})
}

// openDataShard opens a local data shard that must hold exactly its recorded length.
func (s *seriesState) openDataShard(shard parity.DataShard) (*parity.DataFile, error) {
	if s.dataDirectory == "" {
		return nil, errDataScratchUnset
	}
	file, err := parity.OpenDataFile(s.dataDirectory, shard, false)
	if err != nil {
		return nil, fmt.Errorf("%w, %w", errDataShard, err)
	}
	if want := s.validLength(shard); file.Size() != want {
		return nil, errors.Join(fmt.Errorf("%w, shard %s holds %d bytes and %d are recorded",
			errDataShard, shard.FileName(), file.Size(), want), file.Close())
	}
	return file, nil
}

// pending returns the computable groups up to last, stopping at the first that lacks a data shard, which
// missing and the error then name.
func (s *seriesState) pending(last int) (groups []int, missing int, err error) {
	for group := 1; group <= last; group++ {
		switch state, err := s.group(group); state {
		case parityGroupComputable:
			groups = append(groups, group)
		case parityGroupMissing:
			return groups, group, fmt.Errorf("parity group %d cannot be computed, %w", group, err)
		}
	}
	return groups, 0, nil
}

// clean removes the files that interruptions left: temporary files, local parity shards that Media
// hold or that are stale, and data shards whose group is computed. The caller excludes a running computation. Files that
// follow from no record stay.
func (s *seriesState) clean() error {
	remove := func(directory, name string) error {
		if _, ok := s.local[name]; !ok {
			return nil
		}
		if err := os.Remove(filepath.Join(directory, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove a finished shard file failed, %w", err)
		}
		delete(s.local, name)
		return nil
	}
	for name := range s.stale {
		logrus.Warnf("remove a parity shard that was computed from other data than the Library records, series_id=%d shard=%s", s.series.ID, name)
		if err := os.Remove(filepath.Join(s.parityDirectory, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove a stale parity shard failed, %w", err)
		}
	}
	for group := 1; group <= s.lastNumber()+s.params.K-1; group++ {
		for index := 1; index <= s.params.M; index++ {
			shard := parity.ParityShard{Group: group, Index: index}
			if err := remove(s.parityDirectory, shard.FileName()+parity.TemporarySuffix); err != nil {
				return err
			}
			if _, ok := s.onMedia[shard]; !ok {
				continue
			}
			if err := remove(s.parityDirectory, shard.FileName()); err != nil {
				return err
			}
		}
		// A member that still takes data needs its data shards, also those whose group is computed.
		if !s.computed(group) || s.writing() && group >= s.lastNumber() {
			continue
		}
		for _, shard := range s.params.GroupData(group) {
			if err := remove(s.dataDirectory, shard.FileName()); err != nil {
				return err
			}
		}
	}
	return nil
}

// parityShardRecord describes a computed parity shard for the Library, without the Media and place a
// member gives it.
func (s *seriesState) parityShardRecord(shard parity.ParityShard, file *parity.ParityFile) *library.ParityShard {
	return &library.ParityShard{
		SeriesID: s.series.ID, GroupNumber: int64(shard.Group), ShardIndex: shard.Index,
		PayloadBytes: file.Size(), SHA256: file.SHA256(), DataShards: s.groupData(shard),
	}
}

// groupData lists the data shards of a parity shard's group that hold data, each with its coefficient;
// data shards before member 1, after the last member or without data are left out.
func (s *seriesState) groupData(shard parity.ParityShard) *entity.ParityGroupData {
	data := new(entity.ParityGroupData)
	for position, source := range s.params.GroupData(shard.Group) {
		length := s.validLength(source)
		if length == 0 {
			continue
		}
		data.DataShards = append(data.DataShards, &entity.GroupDataShard{
			MediaId: s.members[source.Member].ID, SeriesNumber: int64(source.Member), Index: uint32(source.Index),
			ValidLengthBytes: length, Coefficient: uint32(s.coder.Coefficient(shard.Index, position+1)),
		})
	}
	return data
}

// parityShardHeader describes the parity shard of record for its shard header.
func (s *seriesState) parityShardHeader(shard parity.ParityShard, record *library.ParityShard, closing bool) *entity.ParityShardHeader {
	header := &entity.ParityShardHeader{
		Series: s.series.ToEntity(), Group: record.GroupNumber, Index: uint32(record.ShardIndex),
		PayloadBytes: record.PayloadBytes, PayloadSha256: hex.EncodeToString(record.SHA256),
	}
	for _, source := range record.DataShards.DataShards {
		member := s.members[int(source.SeriesNumber)]
		header.DataShards = append(header.DataShards, &entity.ParityShardSource{
			SeriesNumber: source.SeriesNumber, MediaKind: member.Kind, MediaIdentity: member.Identity, Index: source.Index,
			ValidLengthBytes: source.ValidLengthBytes, Coefficient: source.Coefficient, DataObjects: member.Profile.GetSeries().GetDataObjects(),
		})
	}

	// Parity index r lies on closing Media r once the series closes before its member is written.
	for index := 1; index <= s.params.M; index++ {
		if index == shard.Index {
			continue
		}
		other := parity.ParityShard{Group: shard.Group, Index: index}
		number := s.params.ParityMember(other)
		if closing && number > s.lastNumber() {
			number = s.lastNumber() + index
		}
		header.OtherParityShards = append(header.OtherParityShards, &entity.SeriesParityShard{
			Group: int64(other.Group), Index: uint32(index), SeriesNumber: int64(number),
		})
	}
	return header
}

// writingSettled reports whether the local data shards of the member that still takes data have their
// recorded lengths.
func (s *seriesState) writingSettled() bool {
	for index := 1; index <= s.params.K; index++ {
		shard := parity.DataShard{Member: s.lastNumber(), Index: index}
		if s.validLength(shard) == 0 {
			continue
		}
		file, err := s.openDataShard(shard)
		if err != nil {
			return false
		}
		file.Close()
	}
	return true
}

// settleWriting cuts the local data shards of the member that still takes data to its recorded length.
func (s *seriesState) settleWriting() error {
	if !s.writing() {
		return nil
	}
	length := s.last.Profile.GetSeries().DataAreaBytes()
	if s.dataDirectory == "" {
		if length > 0 {
			return errDataScratchUnset
		}
		return nil
	}
	return settleDataArea(s.dataDirectory, s.params, s.lastNumber(), length)
}

// settleDataArea cuts the local data shards of a member to a data area of length bytes, removing those
// without data. A crash leaves them longer than recorded; shorter ones are an error.
func settleDataArea(directory string, params parity.Params, member int, length int64) error {
	for index := 1; index <= params.K; index++ {
		shard, valid := parity.DataShard{Member: member, Index: index}, params.ShardLength(length, index)
		if valid == 0 {
			if err := os.Remove(filepath.Join(directory, shard.FileName())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("remove shard %s failed, %w", shard.FileName(), err)
			}
			continue
		}
		file, err := parity.OpenDataFile(directory, shard, false)
		if err != nil {
			return fmt.Errorf("%w, %w", errDataShard, err)
		}
		if err := errors.Join(file.Truncate(valid), file.Close()); err != nil {
			return fmt.Errorf("%w, %w", errDataShard, err)
		}
	}
	return nil
}
