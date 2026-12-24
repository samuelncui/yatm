package restore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"time"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/executor"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/media"
	"github.com/samuelncui/yatm/internal/parity"
	"github.com/samuelncui/yatm/internal/transfer"
)

// rebuildWindow is how much of a copy is made in memory at once.
const rebuildWindow = 16 << 20

// shardFailure is a part of a shard that could not be read.
type shardFailure struct {
	shardPlace
	from, to    int64
	err         error
	checkedAtNS int64
	// result reports the intermediate result instead of a shard.
	result bool
}

// sourceReader reads the sources of rebuilds, from the loaded Media and the scratch directories, for one
// run of the transfer engine. The run's single lane uses it, one file after another.
type sourceReader struct {
	runner *jobRestoreRunner
	// session is the loaded Media, nil for a run without one.
	session media.ReadSession
	views   map[int64]*executor.SeriesView
	scratch map[shardKey]*executor.ScratchReader
	parity  map[shardKey]*media.ParityShardReader

	// frame is the payload of the last frame read of a parity shard, which many small files share.
	frame struct {
		shard shardKey
		start int64
		data  []byte
	}
	sum, part []byte
}

func (a *jobRestoreRunner) newSourceReader(session media.ReadSession) *sourceReader {
	return &sourceReader{runner: a, session: session, views: make(map[int64]*executor.SeriesView),
		scratch: make(map[shardKey]*executor.ScratchReader), parity: make(map[shardKey]*media.ParityShardReader)}
}

func (r *sourceReader) Close() error {
	var result error
	for key, reader := range r.scratch {
		result = errors.Join(result, reader.Close())
		delete(r.scratch, key)
	}
	return result
}

func (r *sourceReader) view(ctx context.Context, seriesID int64) (*executor.SeriesView, error) {
	if known := r.views[seriesID]; known != nil {
		return known, nil
	}
	view, err := r.runner.exe.ViewSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	r.views[seriesID] = view
	return view, nil
}

// readScratch reads a shard of a scratch directory at off.
func (r *sourceReader) readScratch(ctx context.Context, key shardKey, p []byte, off int64) error {
	reader := r.scratch[key]
	if reader == nil {
		view, err := r.view(ctx, key.series)
		if err != nil {
			return err
		}
		if key.number == 0 {
			reader, err = view.OpenParity(ctx, key.parity())
		} else {
			reader, err = view.OpenData(ctx, key.data())
		}
		if err != nil {
			return err
		}
		r.scratch[key] = reader
	}
	return readFullAt(reader, p, off)
}

// readParity reads the payload of a parity shard on the loaded Media at off, out of whole verified
// frames.
func (r *sourceReader) readParity(ctx context.Context, key shardKey, p []byte, off int64) error {
	// The shard header leads to the payload, once for each shard.
	reader := r.parity[key]
	if reader == nil {
		record, err := r.parityRecord(ctx, key)
		if err != nil {
			return err
		}
		if reader, err = media.OpenParityShard(ctx, r.session, record.Place); err != nil {
			return err
		}
		if sum := hex.EncodeToString(record.SHA256); reader.Header().PayloadSha256 != sum {
			return fmt.Errorf("the parity shard has payload SHA-256 %s and %s is recorded, %w", reader.Header().PayloadSha256, sum, compression.ErrCorrupt)
		}
		r.parity[key] = reader
	}

	for len(p) > 0 {
		inside := off - r.frame.start
		if r.frame.shard != key || inside < 0 || inside >= int64(len(r.frame.data)) {
			if err := r.readFrame(ctx, key, reader, off); err != nil {
				return err
			}
			inside = off - r.frame.start
		}
		n := copy(p, r.frame.data[inside:])
		p, off = p[n:], off+int64(n)
	}
	return nil
}

// readFrame reads the frame that holds the payload's byte at off, whose checksum covers all of it.
func (r *sourceReader) readFrame(ctx context.Context, key shardKey, reader *media.ParityShardReader, off int64) error {
	start, length := reader.Frame(off)
	r.frame.shard, r.frame.start = shardKey{}, start
	if int64(cap(r.frame.data)) < length {
		r.frame.data = make([]byte, length)
	}
	r.frame.data = r.frame.data[:length]
	payload, err := reader.Payload(ctx, start, length)
	if err != nil {
		return err
	}
	_, err = io.ReadFull(payload, r.frame.data)
	if err == nil {
		// Only the end of the range tells that the frame has been verified.
		_, err = io.Copy(io.Discard, payload)
	}
	if err := errors.Join(err, payload.Close()); err != nil {
		return err
	}
	r.frame.shard = key
	return nil
}

func (r *sourceReader) parityRecord(ctx context.Context, key shardKey) (*library.ParityShard, error) {
	view, err := r.view(ctx, key.series)
	if err != nil {
		return nil, err
	}
	for _, record := range view.Parity(key.group) {
		if record.ShardIndex == int(key.index) && record.MediaID != 0 {
			return record, nil
		}
	}
	return nil, fmt.Errorf("parity shard %d of group %d is not recorded", key.index, key.group)
}

// openData opens length raw bytes of a data shard on the loaded Media at off.
func (r *sourceReader) openData(ctx context.Context, key shardKey, off, length int64) (io.ReadCloser, error) {
	view, err := r.view(ctx, key.series)
	if err != nil {
		return nil, err
	}
	member := view.Member(key.number)
	if member == nil {
		return nil, fmt.Errorf("member %d of Media series %d is not recorded", key.number, key.series)
	}
	pieces, err := member.Profile.GetSeries().DataAreaRange(int64(key.index-1)*view.Params().ShardSize+off, length)
	if err != nil {
		return nil, err
	}
	return &dataRange{ctx: ctx, session: r.session, pieces: pieces}, nil
}

// dataRange reads consecutive parts of data objects.
type dataRange struct {
	ctx     context.Context
	session media.ReadSession
	pieces  []entity.DataAreaPiece
	open    io.ReadCloser
}

func (d *dataRange) Read(p []byte) (int, error) {
	for {
		if d.open == nil {
			if len(d.pieces) == 0 {
				return 0, io.EOF
			}
			var err error
			if d.open, err = media.ReadDataArea(d.ctx, d.session, d.pieces[0]); err != nil {
				return 0, err
			}
			d.pieces = d.pieces[1:]
		}
		n, err := d.open.Read(p)
		if err == io.EOF {
			err = d.Close()
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (d *dataRange) Close() error {
	if d.open == nil {
		return nil
	}
	open := d.open
	d.open = nil
	return open.Close()
}

// rebuildSource makes the stored bytes of one copy as far as this step's sources go: its intermediate
// result plus the sources that adds selects, each times its factor. Read as a transfer source it gives
// those bytes, which are the next intermediate result; the last step reads the file out of them.
type rebuildSource struct {
	reader  *sourceReader
	itemID  int64
	rebuild *entity.RestoreRebuild
	adds    func(*entity.RestoreRebuildSource) bool
	// failure is what ended the last read, nil when the read or what it gave is not at fault.
	failure *shardFailure
}

// Open starts the bytes as a file for the transfer engine.
func (s *rebuildSource) Open(ctx context.Context) (fs.File, error) {
	stream, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// stream starts the bytes for a reader of the file they hold.
func (s *rebuildSource) stream(ctx context.Context) (io.ReadCloser, error) {
	stream, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (s *rebuildSource) open(ctx context.Context) (*rebuildStream, error) {
	stream := &rebuildStream{ctx: ctx, source: s}
	if s.rebuild.Generation != 0 {
		var err error
		if stream.result, err = s.reader.runner.exe.OpenRestoreResult(ctx, s.reader.runner.job.ID, resultName(s.itemID, s.rebuild.Generation)); err != nil {
			return nil, stream.fail(&shardFailure{result: true}, err)
		}
	}
	return stream, nil
}

// rebuildStream is one pass over the bytes of a rebuildSource.
type rebuildStream struct {
	ctx    context.Context
	source *rebuildSource
	result *executor.ScratchReader

	piece  int           // the piece being made
	inside int64         // the bytes made of it
	made   int64         // the bytes made of the copy
	window []byte        // made and not yet read
	raw    io.ReadCloser // the piece's raw source on the loaded Media
}

func (s *rebuildStream) Read(p []byte) (int, error) {
	if len(s.window) == 0 {
		if s.piece == len(s.source.rebuild.Pieces) {
			return 0, io.EOF
		}
		if err := s.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, s.window)
	s.window = s.window[n:]
	return n, nil
}

// fill makes the next window. Windows end at the same offsets of every shard, so no block of a scratch
// file is read twice.
func (s *rebuildStream) fill() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	reader, piece := s.source.reader, s.source.rebuild.Pieces[s.piece]
	offset := piece.Offset + s.inside
	n := min(rebuildWindow-offset%rebuildWindow, piece.Length-s.inside)
	if int64(len(reader.sum)) < n {
		reader.sum, reader.part = make([]byte, n), make([]byte, n)
	}
	sum := reader.sum[:n]
	clear(sum)
	if s.result != nil {
		if err := readFullAt(s.result, sum, s.made); err != nil {
			return s.fail(&shardFailure{result: true}, err)
		}
	}

	// A shorter shard counts as zeros past its end.
	for _, source := range piece.Sources {
		length := min(n, source.Length-s.inside)
		if length <= 0 || !s.source.adds(source) {
			continue
		}
		part := reader.part[:length]
		place := shardPlace{shard: sourceKey(s.source.rebuild, piece, source), mediaID: source.MediaId}
		if read, err := s.read(piece, source, place, part, offset); err != nil {
			return s.fail(&shardFailure{shardPlace: place, from: offset + int64(read), to: offset + length}, err)
		}
		if err := parity.AddScaled(sum, part, byte(source.Factor)); err != nil {
			return err
		}
	}
	s.window, s.inside, s.made = sum, s.inside+n, s.made+n
	if s.inside < piece.Length {
		return nil
	}
	s.piece, s.inside = s.piece+1, 0
	return s.closeRaw()
}

// read fills p with a source's bytes at offset of its shard. After a failure it returns how many are good:
// none of those that a checksum covers together.
func (s *rebuildStream) read(piece *entity.RestoreRebuildPiece, source *entity.RestoreRebuildSource, place shardPlace, p []byte, offset int64) (read int, err error) {
	reader := s.source.reader
	switch {
	case place.mediaID == 0:
		return 0, reader.readScratch(s.ctx, place.shard, p, offset)
	case place.shard.number == 0:
		return 0, reader.readParity(s.ctx, place.shard, p, offset)
	}

	// A member holds one shard of a group, so the piece has one raw source and reads it in one go.
	if s.raw == nil {
		if s.raw, err = reader.openData(s.ctx, place.shard, piece.Offset, source.Length); err != nil {
			return 0, err
		}
	}
	return io.ReadFull(s.raw, p)
}

// fail records what could not be read and lets later files go on, unless the read ends as a whole.
func (s *rebuildStream) fail(failure *shardFailure, err error) error {
	if s.ctx.Err() != nil || media.IsReadUnavailable(err) {
		return err
	}
	failure.err, failure.checkedAtNS = err, time.Now().UnixNano()
	s.source.failure = failure
	what := "the intermediate result"
	switch {
	case failure.result:
	case failure.shard.number == 0:
		what = fmt.Sprintf("parity shard %d of group %d", failure.shard.index, failure.shard.group)
	default:
		what = fmt.Sprintf("data shard %d of member %d", failure.shard.index, failure.shard.number)
	}
	return fmt.Errorf("read %s for a rebuild failed, %w, %w", what, err, transfer.ErrMemberSettled)
}

func (s *rebuildStream) closeRaw() error {
	if s.raw == nil {
		return nil
	}
	raw := s.raw
	s.raw = nil
	return raw.Close()
}

func (s *rebuildStream) Close() error {
	err := s.closeRaw()
	if s.result != nil {
		err = errors.Join(err, s.result.Close())
	}
	return err
}

func (s *rebuildStream) Stat() (fs.FileInfo, error) {
	return resultInfo{name: path.Base(s.source.rebuild.MediaPath), size: s.source.rebuild.StoredSize}, nil
}

// resultInfo describes an intermediate result as a file.
type resultInfo struct {
	name string
	size int64
}

func (i resultInfo) Name() string       { return i.name }
func (i resultInfo) Size() int64        { return i.size }
func (i resultInfo) Mode() fs.FileMode  { return 0o600 }
func (i resultInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (i resultInfo) IsDir() bool        { return false }
func (i resultInfo) Sys() any           { return nil }

// readFullAt fills p; a file that ends before is io.ErrUnexpectedEOF.
func readFullAt(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// resultName names a generation of a file's intermediate result.
func resultName(itemID int64, generation uint64) string {
	return fmt.Sprintf("%d-%d", itemID, generation)
}
