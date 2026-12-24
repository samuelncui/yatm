package restore

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/parity"
	"gorm.io/gorm"
)

// shardKey names one shard of a Media series: a data shard by its member's series number and its place in
// that member's data area, a parity shard by its index in the group, with series number 0.
type shardKey struct {
	series, group, number int64
	index                 uint32
}

func (k shardKey) data() parity.DataShard {
	return parity.DataShard{Member: int(k.number), Index: int(k.index)}
}

func (k shardKey) parity() parity.ParityShard {
	return parity.ParityShard{Group: int(k.group), Index: int(k.index)}
}

// sourceKey returns the shard a rebuild source names.
func sourceKey(rebuild *entity.RestoreRebuild, piece *entity.RestoreRebuildPiece, source *entity.RestoreRebuildSource) shardKey {
	return shardKey{series: rebuild.SeriesId, group: piece.Group, number: source.SeriesNumber, index: source.Index}
}

// spans are ranges of bytes, from the first up to but not including the second.
type spans [][2]int64

func (s spans) overlap(from, to int64) bool {
	return slices.ContainsFunc(s, func(span [2]int64) bool { return span[0] < to && from < span[1] })
}

// sortedSpans are ordered and disjoint.
type sortedSpans spans

func newSortedSpans(values spans) sortedSpans {
	slices.SortFunc(values, func(a, b [2]int64) int { return cmp.Compare(a[0], b[0]) })
	merged := values[:0]
	for _, value := range values {
		if last := len(merged) - 1; last >= 0 && value[0] <= merged[last][1] {
			merged[last][1] = max(merged[last][1], value[1])
			continue
		}
		merged = append(merged, value)
	}
	return sortedSpans(merged)
}

func (s sortedSpans) overlap(from, to int64) bool {
	i := sort.Search(len(s), func(i int) bool { return s[i][1] > from })
	return i < len(s) && s[i][0] < to
}

// orderKey sorts as its nonnegative values do.
func orderKey(values ...int64) []byte {
	var key []byte
	for _, value := range values {
		key = binary.BigEndian.AppendUint64(key, uint64(value))
	}
	return key
}

// shardPlace is a shard at the place it is read from: a Media, or the scratch directories with ID 0.
type shardPlace struct {
	shard   shardKey
	mediaID int64
}

// unreadable are the parts of shards that could not be read, apart from the health the Library records.
type unreadable map[shardPlace]spans

func (u unreadable) add(place shardPlace, from, to int64) {
	if known := u[place]; len(known) > 0 && known[len(known)-1][1] == from {
		known[len(known)-1][1] = to
		return
	}
	u[place] = append(u[place], [2]int64{from, to})
}

// rebuildPlanner decides from which shards the stored bytes of copies can be made. It reads the Library
// and the scratch directories once, so it serves one planning.
type rebuildPlanner struct {
	runner *jobRestoreRunner
	series map[int64]*plannedSeries
	media  map[int64]*library.Media
	// lost are the members that pending copies of the Job are on and that were marked lost since.
	lost []int64
	// suspect are the parts of members whose copies this Job could not read for a reason that does not
	// decide their health.
	suspect unreadable
}

type plannedSeries struct {
	*executor.SeriesView
	// bad are the parts of the members' data areas that hold copies recorded as anything but healthy.
	bad map[int64]sortedSpans
}

func (a *jobRestoreRunner) newRebuildPlanner() *rebuildPlanner {
	return &rebuildPlanner{runner: a, series: make(map[int64]*plannedSeries), media: make(map[int64]*library.Media), suspect: make(unreadable)}
}

// view returns a series, nil for one whose record is deleted.
func (p *rebuildPlanner) view(ctx context.Context, seriesID int64) (*plannedSeries, error) {
	if known, ok := p.series[seriesID]; ok {
		return known, nil
	}
	view, err := p.runner.exe.ViewSeries(ctx, seriesID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		p.series[seriesID] = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	planned := &plannedSeries{SeriesView: view, bad: make(map[int64]sortedSpans)}
	p.series[seriesID] = planned
	return planned, nil
}

// badSpans returns the parts of a member's data area whose copies are recorded as not healthy.
func (p *rebuildPlanner) badSpans(ctx context.Context, series *plannedSeries, member *library.Media) (sortedSpans, error) {
	if known, ok := series.bad[*member.SeriesNumber]; ok {
		return known, nil
	}
	var bad spans
	unusable := []entity.PositionHealth{entity.PositionHealth_POSITION_HEALTH_DAMAGED, entity.PositionHealth_POSITION_HEALTH_MISSING,
		entity.PositionHealth_POSITION_HEALTH_UNREADABLE, entity.PositionHealth_POSITION_HEALTH_PENDING_CHANGED, entity.PositionHealth_POSITION_HEALTH_PENDING_VANISHED}
	for after, more := "", true; more; {
		var positions []*library.Position
		var err error
		if positions, more, err = p.runner.exe.Lib().ListMediaPositionsByHealth(ctx, member.ID, unusable, after, 1000); err != nil {
			return nil, err
		}
		for _, position := range positions {
			after = position.Path
			if start, stored, known := storedRange(member, position.StorageMetadata, position.StoredSize); known {
				bad = append(bad, [2]int64{start, start + stored})
			}
		}
	}
	series.bad[*member.SeriesNumber] = newSortedSpans(bad)
	return series.bad[*member.SeriesNumber], nil
}

// storedRange returns where in a member's data area the frames of a copy lie; known is false for a copy
// that is in none of its data objects.
func storedRange(member *library.Media, metadata *entity.StorageMetadata, stored *int64) (start, length int64, known bool) {
	if metadata.GetTar() == nil || stored == nil {
		return 0, 0, false
	}
	start, known = member.Profile.GetSeries().DataAreaOffset(metadata.GetTar())
	return start, *stored, known
}

// cut divides length bytes of a member's data area at start into the pieces that lie in one data shard.
func (s *plannedSeries) cut(member *library.Media, start, length int64) ([]*entity.RestoreRebuildPiece, error) {
	size := s.Params().ShardSize
	var pieces []*entity.RestoreRebuildPiece
	for length > 0 {
		index, offset := start/size+1, start%size
		n := min(size-offset, length)
		var group int64
		for _, shard := range member.Profile.Series.DataShards {
			if int64(shard.Index) == index {
				group = shard.Group
			}
		}
		if group == 0 {
			return nil, fmt.Errorf("member %d records no data shard %d", *member.SeriesNumber, index)
		}
		pieces = append(pieces, &entity.RestoreRebuildPiece{Group: group, SeriesNumber: *member.SeriesNumber, Index: uint32(index), Offset: offset, Length: n})
		start, length = start+n, length-n
	}
	return pieces, nil
}

// usableShard is a shard that can take part in making a piece, with the bytes it holds in all, as the
// equation it is over the group's data shards that hold bytes of the piece.
type usableShard struct {
	shardPlace
	valid    int64
	equation []byte
}

// pieceSystem is everything that can make one piece. The first column of the equations is the piece
// itself.
type pieceSystem struct {
	target shardKey
	shards []usableShard
}

// system finds the shards that hold bytes of a piece and can be used now. Data shards of the group without
// data there count as zeros and need no source. retry also admits what this Job failed to read for a
// reason that does not decide its health. A deleted series or member leaves the piece without any shard.
func (p *rebuildPlanner) system(ctx context.Context, seriesID int64, piece *entity.RestoreRebuildPiece, retry bool) (*pieceSystem, error) {
	series, err := p.view(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	system := &pieceSystem{target: shardKey{series: seriesID, group: piece.Group, number: piece.SeriesNumber, index: piece.Index}}
	if series == nil || series.Member(piece.SeriesNumber) == nil {
		return system, nil
	}
	from, to := piece.Offset, piece.Offset+piece.Length
	usable := func(place shardPlace) bool {
		return !p.runner.unreadable.overlaps(place, from, to) &&
			(retry || !p.runner.undecided.overlaps(place, from, to) && !p.suspect.overlaps(place, from, to))
	}

	// The recorded equations name the group's data shards; the piece's own comes first.
	records := series.Parity(piece.Group)
	columns := []shardKey{system.target}
	valid := map[shardKey]int64{system.target: series.Params().ShardLength(series.Member(piece.SeriesNumber).Profile.GetSeries().DataAreaBytes(), int(piece.Index))}
	for _, record := range records {
		for _, source := range record.DataShards.GetDataShards() {
			key := shardKey{series: seriesID, group: piece.Group, number: source.SeriesNumber, index: source.Index}
			if source.ValidLengthBytes <= from || slices.Contains(columns, key) {
				continue
			}
			columns = append(columns, key)
			valid[key] = source.ValidLengthBytes
		}
	}

	// A data shard is read from the scratch directory, or raw from its Media where no copy is known to
	// be bad. The piece's own Media is what the rebuild replaces.
	for column, key := range columns {
		equation := make([]byte, len(columns))
		equation[column] = 1
		if place := (shardPlace{shard: key}); series.LocalData(key.data()) && usable(place) {
			system.shards = append(system.shards, usableShard{shardPlace: place, valid: valid[key], equation: equation})
			continue
		}
		member := series.Member(key.number)
		if column == 0 || member == nil || member.Profile.GetSeries().GetLost() {
			continue
		}
		bad, err := p.badSpans(ctx, series, member)
		if err != nil {
			return nil, err
		}
		start := int64(key.index-1) * series.Params().ShardSize
		if place := (shardPlace{shard: key, mediaID: member.ID}); !bad.overlap(start+from, start+min(to, valid[key])) && usable(place) {
			system.shards = append(system.shards, usableShard{shardPlace: place, valid: valid[key], equation: equation})
		}
	}

	// A parity shard is its recorded equation, whatever code gave the coefficients.
	for _, record := range records {
		key := shardKey{series: seriesID, group: piece.Group, index: uint32(record.ShardIndex)}
		place := shardPlace{shard: key}
		if !series.LocalParity(key.parity()) || !usable(place) {
			place.mediaID = record.MediaID
			if place.mediaID == 0 || record.HealthStatus != entity.PositionHealth_POSITION_HEALTH_HEALTHY || !usable(place) {
				continue
			}
		}
		equation := make([]byte, len(columns))
		for _, source := range record.DataShards.GetDataShards() {
			if column := slices.Index(columns, shardKey{series: seriesID, group: piece.Group, number: source.SeriesNumber, index: source.Index}); column >= 0 {
				equation[column] = byte(source.Coefficient)
			}
		}
		system.shards = append(system.shards, usableShard{shardPlace: place, valid: record.PayloadBytes, equation: equation})
	}
	return system, nil
}

func (u unreadable) overlaps(place shardPlace, from, to int64) bool {
	return u[place].overlap(from, to)
}

// find returns the usable shard with a key, nil when it cannot be used.
func (s *pieceSystem) find(key shardKey) *usableShard {
	for i := range s.shards {
		if s.shards[i].shard == key {
			return &s.shards[i]
		}
	}
	return nil
}

// signature is equal for the pieces that the same shards make in the same way.
func (s *pieceSystem) signature() string {
	key := orderKey(s.target.series, s.target.group, s.target.number, int64(s.target.index))
	for _, shard := range s.shards {
		key = append(key, orderKey(shard.shard.number, int64(shard.shard.index), shard.mediaID)...)
		key = append(key, shard.equation...)
	}
	return string(key)
}

// solve returns the factor of each shard whose sum is the piece, 0 for one that is not needed. rank orders
// the Media to use, the scratch directories always being first, and refuses a Media with a negative one.
// It reports false when the shards do not determine the piece.
func (s *pieceSystem) solve(rank func(mediaID int64) int) ([]byte, bool) {
	type choice struct{ shard, rank int }
	var choices []choice
	for i, shard := range s.shards {
		order := 0
		if shard.mediaID != 0 {
			if order = rank(shard.mediaID); order < 0 {
				continue
			}
			order++
		}
		choices = append(choices, choice{shard: i, rank: order})
	}
	slices.SortStableFunc(choices, func(a, b choice) int { return a.rank - b.rank })

	equations := make([][]byte, len(choices))
	for i, choice := range choices {
		equations[i] = s.shards[choice.shard].equation
	}
	solved, ok := parity.Solve(equations, 0)
	if !ok {
		return nil, false
	}
	factors := make([]byte, len(s.shards))
	for i, choice := range choices {
		factors[choice.shard] = solved[i]
	}
	return factors, true
}

// chooseMedia returns the Media to load besides those of loaded, which the Job loads anyway, so that every
// system can be solved. Starting from every Media it drops one after another while the rest suffices,
// first those that can take part in the fewest groups: for a whole failed member that leaves 2k − m.
func chooseMedia(systems []*pieceSystem, loaded map[int64]bool) map[int64]bool {
	// Count the groups each Media takes part in, a group once for each shard that is rebuilt there.
	groups := make(map[int64]map[shardKey]struct{})
	for _, system := range systems {
		for _, shard := range system.shards {
			if shard.mediaID == 0 || loaded[shard.mediaID] {
				continue
			}
			if groups[shard.mediaID] == nil {
				groups[shard.mediaID] = make(map[shardKey]struct{})
			}
			groups[shard.mediaID][system.target] = struct{}{}
		}
	}
	candidates := make([]int64, 0, len(groups))
	chosen := make(map[int64]bool, len(groups))
	for mediaID := range groups {
		candidates = append(candidates, mediaID)
		chosen[mediaID] = true
	}
	slices.SortFunc(candidates, func(a, b int64) int {
		if n := len(groups[a]) - len(groups[b]); n != 0 {
			return n
		}
		return cmp.Compare(a, b)
	})

	// Drop what no piece needs.
	for _, mediaID := range candidates {
		delete(chosen, mediaID)
		for _, system := range systems {
			if !slices.ContainsFunc(system.shards, func(shard usableShard) bool { return shard.mediaID == mediaID }) {
				continue
			}
			if _, ok := system.solve(rankMedia(chosen, loaded)); !ok {
				chosen[mediaID] = true
				break
			}
		}
	}
	return chosen
}

// rankMedia prefers the Media the Job loads anyway and refuses those that are not chosen.
func rankMedia(chosen, loaded map[int64]bool) func(int64) int {
	return func(mediaID int64) int {
		switch {
		case loaded[mediaID]:
			return 0
		case chosen[mediaID]:
			return 1
		default:
			return -1
		}
	}
}

// plannedRebuild is a file whose rebuild is possible, before its Media are chosen.
type plannedRebuild struct {
	itemID  int64
	rebuild *entity.RestoreRebuild
	systems []*pieceSystem // one for each piece
}

// errNoSeriesCopy reports a version none of whose copies is on a Media series member.
var errNoSeriesCopy = errors.New("no copy of it is on a Media series member")

// prepare finds a copy of a version whose stored bytes can be made, preferring one whose raw copy is
// still in the scratch directory. The error of a nil result says why there is none.
func (p *rebuildPlanner) prepare(ctx context.Context, signature []byte, retry bool) (_ *plannedRebuild, reason, err error) {
	reason = errNoSeriesCopy
	var found *plannedRebuild
	for after, more := int64(0), true; more; {
		var positions []*library.Position
		if positions, more, err = p.runner.exe.Lib().ListContentCopies(ctx, signature, after, batchSize); err != nil {
			return nil, nil, err
		}
		for _, position := range positions {
			after = position.ID
			planned, unsolved, err := p.preparePosition(ctx, position, retry)
			if err != nil {
				return nil, nil, err
			}
			if unsolved != nil {
				reason = unsolved
			}
			if planned == nil {
				continue
			}
			if planned.raw() {
				return planned, nil, nil
			}
			if found == nil {
				found = planned
			}
		}
	}
	return found, reason, nil
}

func (p *rebuildPlanner) preparePosition(ctx context.Context, position *library.Position, retry bool) (_ *plannedRebuild, reason, err error) {
	// Only a series member's data area can be made from other shards.
	member, err := p.mediaByID(ctx, position.MediaID)
	if err != nil || member == nil || member.SeriesID == nil {
		return nil, nil, err
	}
	start, stored, known := storedRange(member, position.StorageMetadata, position.StoredSize)
	if !known {
		return nil, fmt.Errorf("its copy on Media %q lies in no recorded data object", member.Identity), nil
	}
	series, err := p.view(ctx, *member.SeriesID)
	if err != nil || series == nil {
		return nil, nil, err
	}
	pieces, err := series.cut(member, start, stored)
	if err != nil {
		return nil, err, nil
	}

	// Every piece needs a solution.
	planned := &plannedRebuild{rebuild: &entity.RestoreRebuild{MediaPath: position.Path, StoredSize: stored, SeriesId: *member.SeriesID, Pieces: pieces}}
	for _, piece := range pieces {
		system, err := p.system(ctx, *member.SeriesID, piece, retry)
		if err != nil {
			return nil, nil, err
		}
		if _, ok := system.solve(func(int64) int { return 0 }); !ok {
			return nil, fmt.Errorf("the usable shards of parity group %d do not give data shard %d of Media %q", piece.Group, piece.Index, member.Identity), nil
		}
		planned.systems = append(planned.systems, system)
	}
	return planned, nil, nil
}

// raw reports whether every piece is still in the scratch directory as it was written.
func (r *plannedRebuild) raw() bool {
	return !slices.ContainsFunc(r.systems, func(system *pieceSystem) bool {
		own := system.find(system.target)
		return own == nil || own.mediaID != 0
	})
}

func (p *rebuildPlanner) mediaByID(ctx context.Context, id int64) (*library.Media, error) {
	if media, known := p.media[id]; known {
		return media, nil
	}
	found, err := p.runner.exe.Lib().MGetMedia(ctx, id)
	if err != nil {
		return nil, err
	}
	p.media[id] = found[id]
	return found[id], nil
}

// complete gives every piece its sources among the chosen Media.
func (r *plannedRebuild) complete(rank func(int64) int) error {
	for i, piece := range r.rebuild.Pieces {
		system := r.systems[i]
		factors, ok := system.solve(rank)
		if !ok {
			return fmt.Errorf("the chosen Media do not give data shard %d of member %d", piece.Index, piece.SeriesNumber)
		}
		piece.Sources = nil
		for j, factor := range factors {
			if shard := system.shards[j]; factor != 0 {
				piece.Sources = append(piece.Sources, &entity.RestoreRebuildSource{
					SeriesNumber: shard.shard.number, Index: shard.shard.index, Factor: uint32(factor),
					Length: min(shard.valid-piece.Offset, piece.Length), MediaId: shard.mediaID,
				})
			}
		}
	}
	return nil
}

// renew looks for the sources of a planned rebuild where they are now, since a shard moves from the scratch
// directories to Media, and reports false when one that is still to be read, or one the intermediate
// result holds, is not usable any more. The factors stay valid wherever the same shards are read from.
func (p *rebuildPlanner) renew(ctx context.Context, rebuild *entity.RestoreRebuild, retry bool) (bool, error) {
	for _, piece := range rebuild.Pieces {
		system, err := p.system(ctx, rebuild.SeriesId, piece, retry)
		if err != nil {
			return false, err
		}
		for _, source := range piece.Sources {
			key := sourceKey(rebuild, piece, source)
			if source.Held {
				trusted, err := p.trusted(ctx, key, piece, source)
				if err != nil || !trusted {
					return false, err
				}
				continue
			}
			shard := system.find(key)
			if shard == nil {
				return false, nil
			}
			source.MediaId = shard.mediaID
		}
	}
	return true, nil
}

// trusted reports whether what was read from a Media still counts: a copy found bad since then may have
// been bad when its bytes were read, while a Media lost or deleted since then gave them before.
func (p *rebuildPlanner) trusted(ctx context.Context, key shardKey, piece *entity.RestoreRebuildPiece, source *entity.RestoreRebuildSource) (bool, error) {
	media, err := p.mediaByID(ctx, source.MediaId)
	if err != nil || media == nil || media.Profile.GetSeries().GetLost() {
		return err == nil, err
	}
	series, err := p.view(ctx, key.series)
	if err != nil || series == nil {
		return false, err
	}
	if key.number == 0 {
		for _, record := range series.Parity(key.group) {
			if record.ShardIndex == int(key.index) {
				return record.HealthStatus == entity.PositionHealth_POSITION_HEALTH_HEALTHY, nil
			}
		}
		return false, nil
	}
	bad, err := p.badSpans(ctx, series, media)
	start := int64(key.index-1)*series.Params().ShardSize + piece.Offset
	return !bad.overlap(start, start+source.Length), err
}
