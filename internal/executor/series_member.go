package executor

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	mediapkg "github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
)

// fileListPage bounds the Positions one step of a parity shard's file list holds in memory.
const fileListPage = 1000

// errMemberFile refuses a file that no member of its series takes.
var errMemberFile = errors.New("the file does not fit a member of the Media series")

// CheckFile refuses a file that not even an empty member of the series takes, because the most bytes
// that a write with this Compression can store it in exceed the k data shards of a data area. profile is
// the Media's and may be nil.
func (h *SeriesHold) CheckFile(ctx context.Context, choice *entity.CompressionOptions, profile *entity.MediaProfile, name string, size int64) error {
	compression, err := h.manager.exe.writeCompression(ctx, choice)
	if err != nil {
		return err
	}
	need, err := mediapkg.MemberFileBytes(compression, profile.GetTape().GetTar().GetRecordBytes(), name, size)
	if err != nil {
		return err
	}
	if limit := h.DataAreaBytes(); need > uint64(limit) {
		return usertext.With(fmt.Errorf("%w, path=%q size=%d series=%q data_area=%d bytes; archive it to a Media outside the series",
			errMemberFile, name, size, h.Series.Name, limit), "%q is too large for a member of this Media series. Archive it to a Media outside the series.", name)
	}
	return nil
}

// DataAreaBytes returns the most bytes the data area of a member takes, its k data shards.
func (h *SeriesHold) DataAreaBytes() int64 {
	params := h.Series.Params()
	return int64(params.K) * params.ShardSize
}

// ClosingShard is a parity shard that a closing Media still has to hold.
type ClosingShard struct {
	parity.ParityShard
	PayloadBytes int64
}

// ClosingShards returns what closing an open series still has to write: for each closing Media r at
// index r−1 its parity shards in ascending group order, none for one already written. It changes
// nothing, so a data member written before the closing begins changes the answer.
func (e *Executor) ClosingShards(ctx context.Context, seriesID int64) ([][]ClosingShard, error) {
	state, err := e.loadSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if err := state.checkClosable(); err != nil {
		return nil, err
	}
	media := make([][]ClosingShard, state.params.M)
	for r, shards := range state.closingShards() {
		for _, shard := range shards {
			media[r] = append(media[r], ClosingShard{ParityShard: shard, PayloadBytes: state.payloadLength(shard.Group)})
		}
	}
	return media, nil
}

// Payload returns a reader of the payload that reads its disk in whole turns, ahead of other files there
// because it may feed a Tape. Canceling ctx ends it.
func (s *LocalParityShard) Payload(ctx context.Context) io.Reader {
	return &payloadReader{ctx: ctx, shard: s}
}

// payloadReader reads a parity shard's payload one disk turn at a time, each while the bytes of the turn
// before are taken, so that hashing and writing those does not hold up the disk. It holds two turns' bytes
// between its first and its last read.
type payloadReader struct {
	ctx   context.Context
	shard *LocalParityShard
	// ahead gives the turn being read, which ends before offset; nil before the first read.
	ahead  chan payloadTurn
	offset int64
	// held is the buffer of the turn whose bytes are taken, and unread what is left of them.
	held   []byte
	unread []byte
}

type payloadTurn struct {
	data []byte
	err  error
}

func (r *payloadReader) Read(p []byte) (int, error) {
	if r.ahead == nil {
		r.ahead = make(chan payloadTurn, 1)
		r.readAhead(nil)
	}
	if len(r.unread) == 0 {
		// Every later read ends like the one that found the end or a failure.
		turn := <-r.ahead
		if turn.err != nil {
			r.held = nil
			r.ahead <- turn
			return 0, turn.err
		}
		free := r.held
		r.held, r.unread = turn.data, turn.data
		r.readAhead(free)
	}
	n := copy(p, r.unread)
	r.unread = r.unread[n:]
	return n, nil
}

// readAhead starts to read the next turn into buffer, or into a new one when that is nil.
func (r *payloadReader) readAhead(buffer []byte) {
	length := min(r.shard.turnBytes, r.shard.Size()-r.offset)
	if length == 0 {
		r.ahead <- payloadTurn{err: io.EOF}
		return
	}
	if buffer == nil {
		buffer = make([]byte, length)
	}
	offset := r.offset
	r.offset += length
	go func() {
		err := r.shard.readTurn(r.ctx, buffer[:length], offset)
		r.ahead <- payloadTurn{data: buffer[:length], err: err}
	}()
}

// readTurn fills buffer with the payload at offset in one disk turn.
func (s *LocalParityShard) readTurn(ctx context.Context, buffer []byte, offset int64) error {
	stream, err := s.turns.Stream(s.path, transfer.TapeFeedWeight, s.turnBytes)
	if err != nil {
		return err
	}
	defer stream.Close()
	if _, err := stream.Turn(ctx); err != nil {
		return err
	}
	_, err = s.ReadAt(buffer, offset)
	return err
}

// WalkShardFiles yields the file list of a parity shard: for each data shard of its record in turn, the
// record of every copy with a byte in it, those of one directory together and by name.
func (h *SeriesHold) WalkShardFiles(ctx context.Context, record *library.ParityShard, yield func(line []byte) error) error {
	lib := h.manager.exe.lib
	for _, shard := range record.DataShards.GetDataShards() {
		member, err := lib.GetMedia(ctx, shard.MediaId)
		if err != nil {
			return err
		}
		from := int64(shard.Index-1) * h.Series.Params().ShardSize
		for after := ""; ; {
			page, err := lib.ListMediaFilePositions(ctx, member.ID, after, fileListPage)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				break
			}
			after = page[len(page)-1].Path
			for _, position := range page {
				start, ok := member.Profile.GetSeries().DataAreaOffset(position.StorageMetadata.GetTar())
				if !ok || position.StoredSize == nil {
					return fmt.Errorf("%w, copy %q of Media %d lies outside its data area", library.ErrInvalidSeries, position.Path, member.ID)
				}
				if start >= from+shard.ValidLengthBytes || start+*position.StoredSize <= from {
					continue
				}
				line, err := library.PositionRecord(position)
				if err != nil {
					return err
				}
				if err := yield(line); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
