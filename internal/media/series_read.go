package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"

	"github.com/minio/sha256-simd"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/fileio"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// maxSeriesHeaderBytes bounds the JSON of a Media header or a shard header before it is read into memory.
const maxSeriesHeaderBytes = 16 << 20

// objectReader is the part of a ReadSession that opens objects, which a mounted filesystem offers before
// its Session exists.
type objectReader interface {
	OpenObject(ctx context.Context, place *entity.SeriesPlace, offset uint64) (io.ReadCloser, error)
}

// ReadSeriesHeader returns the Media header of the Media of session, nil when it has none, as a Media
// outside a series. A Media header that cannot be decoded is damaged, as IsDecodeFailure reports.
func ReadSeriesHeader(ctx context.Context, session ReadSession) (*entity.SeriesMediaHeader, error) {
	if session.Media().Profile.GetTape().GetTar() != nil {
		return readMediaHeader(ctx, session, &entity.SeriesPlace{Place: &entity.SeriesPlace_TapeFile{}})
	}
	return readMediaHeader(ctx, session, &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: seriesHeaderPath}})
}

func readMediaHeader(ctx context.Context, objects objectReader, place *entity.SeriesPlace) (*entity.SeriesMediaHeader, error) {
	source, err := openSeriesObject(ctx, objects, place)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open the Media header failed, %w", err)
	}
	defer source.Close()

	// The first Tape file of a Tape outside a series starts with a file of the user.
	member, err := framedtar.NewReader(source).Next()
	if err == nil && member.Header().Name != seriesHeaderName {
		return nil, nil
	}
	header := new(entity.SeriesMediaHeader)
	if err == nil {
		err = readSeriesJSON(member, header)
	}
	if err == nil && (header.SeriesNumber < 1 || header.Series == nil) {
		err = errors.New("it names no Media series member")
	}
	if err != nil {
		return nil, fmt.Errorf("read the Media header failed, %w", source.damaged(err))
	}
	return header, nil
}

// ReadDataArea returns the raw bytes of one piece of a member's data area, as SeriesMemberProfile's
// DataAreaRange maps a range to pieces. An object that ends before the piece does is damaged.
func ReadDataArea(ctx context.Context, session ReadSession, piece entity.DataAreaPiece) (io.ReadCloser, error) {
	object, err := session.OpenObject(ctx, piece.Place, uint64(piece.Offset))
	if err != nil {
		return nil, fmt.Errorf("open a data object failed, offset=%d, %w", piece.Offset, err)
	}
	return &dataAreaReader{ReadCloser: object, left: piece.Length}, nil
}

type dataAreaReader struct {
	io.ReadCloser
	left int64
}

func (r *dataAreaReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	n, err := r.ReadCloser.Read(p[:min(int64(len(p)), r.left)])
	r.left -= int64(n)
	if err == io.EOF && r.left > 0 {
		err = fmt.Errorf("a data object ends %d bytes early, %w", r.left, compression.ErrTruncated)
	}
	return n, err
}

// ParityShardReader reads one parity shard on a Media series member.
type ParityShardReader struct {
	session ReadSession
	place   *entity.SeriesPlace
	header  *entity.ParityShardHeader
	payload *framedtar.MemberReader
}

// OpenParityShard reads the shard header of the parity shard at place and finds its payload.
func OpenParityShard(ctx context.Context, session ReadSession, place *entity.SeriesPlace) (*ParityShardReader, error) {
	source, err := openSeriesObject(ctx, session, place)
	if err != nil {
		return nil, fmt.Errorf("open a parity shard failed, %w", err)
	}
	defer source.Close()
	header, payload, err := readShardHeader(framedtar.NewReader(source))
	if err != nil {
		return nil, fmt.Errorf("read a shard header failed, %w", source.damaged(err))
	}
	return &ParityShardReader{session: session, place: place, header: header, payload: payload}, nil
}

// Header returns the facts of the shard header.
func (p *ParityShardReader) Header() *entity.ParityShardHeader { return p.header }

// Payload reads length bytes of the payload from offset on, without reading what lies before them. Its
// io.EOF means that every frame the bytes came from has been verified.
func (p *ParityShardReader) Payload(ctx context.Context, offset, length int64) (io.ReadCloser, error) {
	if offset < 0 || length < 0 || offset > p.header.PayloadBytes-length {
		return nil, fmt.Errorf("the payload holds %d bytes, not %d at offset %d", p.header.PayloadBytes, length, offset)
	}
	start, before := p.payload.RawFrame(uint64(offset), parityFrameBytes)
	source, err := p.session.OpenObject(ctx, p.place, start)
	if err != nil {
		return nil, fmt.Errorf("open a parity shard payload failed, offset=%d, %w", offset, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{framedtar.OpenRange(source, before, uint64(length)), source}, nil
}

// Frame returns the part of the payload that the frame holding its byte at offset holds, so that a caller
// that goes through the payload in pieces can read and verify each frame once.
func (p *ParityShardReader) Frame(offset int64) (start, length int64) {
	_, before := p.payload.RawFrame(uint64(offset), parityFrameBytes)
	start = max(offset-int64(before), 0)
	return start, min(offset-int64(before)+parityFrameBytes, p.header.PayloadBytes) - start
}

// CheckParityShard reads the whole parity shard at place once: its shard header must be complete, its
// payload must have the length and SHA-256 the header says, and its file list must be readable. read,
// when set, receives the payload bytes as they are read. It returns the shard header, with any failure
// found behind it, for the caller to compare with the Library's record.
func CheckParityShard(ctx context.Context, session ReadSession, place *entity.SeriesPlace, read func(bytes int64)) (*entity.ParityShardHeader, error) {
	source, err := openSeriesObject(ctx, session, place)
	if err != nil {
		return nil, fmt.Errorf("open a parity shard failed, %w", err)
	}
	defer source.Close()
	members := framedtar.NewReader(source)
	header, payload, err := readShardHeader(members)
	if err == nil {
		err = checkShardContent(ctx, members, header, payload, read)
	}
	if err != nil {
		return header, fmt.Errorf("check a parity shard failed, %w", source.damaged(err))
	}
	return header, nil
}

// checkShardContent reads the payload and what follows it.
func checkShardContent(ctx context.Context, members *framedtar.Reader, header *entity.ParityShardHeader, payload *framedtar.MemberReader, read func(int64)) error {
	hash, buffer := sha256.New(), make([]byte, 1<<20)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := payload.Read(buffer)
		hash.Write(buffer[:n])
		if read != nil {
			read(int64(n))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if sum := hex.EncodeToString(hash.Sum(nil)); sum != header.PayloadSha256 {
		return fmt.Errorf("the payload has SHA-256 %s, its header says %s", sum, header.PayloadSha256)
	}

	// The file list ends the object.
	files, err := members.Next()
	if err != nil {
		return fmt.Errorf("open the file list failed, %w", noMember(err))
	}
	if name := files.Header().Name; name != parityMemberDirectory(header)+"/files.jsonl" {
		return fmt.Errorf("the parity shard has no file list, member=%q", name)
	}
	if _, err := io.Copy(io.Discard, files); err != nil {
		return fmt.Errorf("read the file list failed, %w", err)
	}
	if _, err := members.Next(); err != io.EOF {
		return fmt.Errorf("the file list does not end the parity shard, %w", noMember(err))
	}
	return nil
}

// readShardHeader reads the shard header and opens the payload behind it.
func readShardHeader(members *framedtar.Reader) (*entity.ParityShardHeader, *framedtar.MemberReader, error) {
	member, err := members.Next()
	if err != nil {
		return nil, nil, noMember(err)
	}
	header := new(entity.ParityShardHeader)
	if err := readSeriesJSON(member, header); err != nil {
		return nil, nil, err
	}

	// The names bind the members to the group and index in the header.
	directory := parityMemberDirectory(header)
	if name := member.Header().Name; name != directory+"/header.json" || header.Series == nil || header.Group < 1 || header.Index < 1 {
		return nil, nil, fmt.Errorf("the object holds no parity shard, member=%q", name)
	}
	payload, err := members.Next()
	if err != nil {
		return header, nil, noMember(err)
	}
	if name, size := payload.Header().Name, payload.Header().Info.Size(); name != directory+"/payload" || size != header.PayloadBytes {
		return header, nil, fmt.Errorf("the shard header describes another payload, member=%q size=%d want=%d", name, size, header.PayloadBytes)
	}
	return header, payload, nil
}

// noMember states what a missing or surplus member of an object means.
func noMember(err error) error {
	switch err {
	case nil:
		return errors.New("another member follows")
	case io.EOF:
		return errors.New("the object ends before its last member")
	}
	return err
}

// readSeriesJSON decodes the JSON a member holds. Fields and values a later version added are ignored.
func readSeriesJSON(member *framedtar.MemberReader, message proto.Message) error {
	if size := member.Header().Info.Size(); size > maxSeriesHeaderBytes {
		return fmt.Errorf("member %q takes %d bytes, more than a header", member.Header().Name, size)
	}
	content, err := io.ReadAll(member)
	if err != nil {
		return err
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(content, message); err != nil {
		return fmt.Errorf("decode member %q failed, %w", member.Header().Name, err)
	}
	return nil
}

// seriesObject is an open object that remembers its own read failure, which tells it from damage.
type seriesObject struct {
	io.ReadCloser
	failure error
}

func openSeriesObject(ctx context.Context, objects objectReader, place *entity.SeriesPlace) (*seriesObject, error) {
	object, err := objects.OpenObject(ctx, place, 0)
	if err != nil {
		return nil, err
	}
	return &seriesObject{ReadCloser: object}, nil
}

func (o *seriesObject) Read(p []byte) (int, error) {
	n, err := o.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		o.failure = err
	}
	return n, err
}

// damaged states that content which was read, but does not hold what it must, is damaged. A failure to
// read it stays as it is.
func (o *seriesObject) damaged(err error) error {
	if o.failure != nil || IsDecodeFailure(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w, %w", err, compression.ErrCorrupt)
}

// openMountedFiles returns the files of media mounted at root and the access they allow. A Media series
// member is known from its record, or, on a Media recorded outside a series or not at all, from a Media
// header that names it.
func openMountedFiles(ctx context.Context, root string, media *Descriptor, capabilities Capabilities) (MountedFiles, Capabilities, error) {
	files := MountedFiles{Root: root, lane: new(objectLane)}
	if series := media.Profile.GetSeries(); series != nil {
		files.member, files.objects = true, make([]string, 0, len(series.DataObjects))
		for _, object := range series.DataObjects {
			files.objects = append(files.objects, object.GetPlace().GetPath())
		}
		return files, seriesCapabilities(), nil
	}

	// Another Media's header, or a file that is none, is the user's.
	header, err := readMediaHeader(ctx, files, &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: seriesHeaderPath}})
	if closeErr := files.closeObjects(); IsReadIOError(err) || IsReadUnavailable(err) || closeErr != nil {
		return MountedFiles{}, Capabilities{}, errors.Join(err, closeErr)
	}
	if err != nil || !namesMedia(header, media) {
		return files, capabilities, nil
	}
	if files.objects, err = listDataObjects(root); err != nil {
		return MountedFiles{}, Capabilities{}, err
	}
	files.member = true
	return files, seriesCapabilities(), nil
}

// namesMedia reports whether header is the Media header of media.
func namesMedia(header *entity.SeriesMediaHeader, media *Descriptor) bool {
	return header != nil && header.MediaKind == media.Kind && header.MediaIdentity == media.Identity
}

// listDataObjects returns the paths of the data objects below root in write order.
func listDataObjects(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, entity.SeriesDirectory, "data"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the data objects failed, %w", err)
	}
	var paths []string
	for _, entry := range entries {
		name := path.Join(entity.SeriesDirectory, "data", entry.Name())
		if _, known := entity.DataObjectNumber(name); known {
			paths = append(paths, name)
		}
	}
	slices.SortFunc(paths, func(a, b string) int {
		left, right := entity.TarStorageOrder(&entity.TarMetadata{ObjectPath: a}), entity.TarStorageOrder(&entity.TarMetadata{ObjectPath: b})
		return bytes.Compare(left, right)
	})
	return paths, nil
}

// OpenObject reads the file of an object below the mount root.
func (f MountedFiles) OpenObject(_ context.Context, place *entity.SeriesPlace, offset uint64) (io.ReadCloser, error) {
	if place.GetPath() == "" {
		return nil, fmt.Errorf("a Media with files holds no object at %v", place)
	}

	// Copies read in storage order go on where the one before them ended.
	if object := f.lane.take(place.GetPath()); object != nil {
		if err := object.seek(offset); err != nil {
			return nil, errors.Join(err, object.file.Close())
		}
		return object, nil
	}

	filename, err := ResolveSourcePath(f.Root, place.GetPath())
	if err != nil {
		return nil, err
	}
	input, err := fileio.Open(filename, fileio.ReadBuffered, nil)
	if err != nil {
		return nil, err
	}
	object := &openObject{lane: f.lane, path: place.GetPath(), file: input.File, buffer: bufio.NewReaderSize(input.File, 1<<20)}
	if err := object.seek(offset); err != nil {
		return nil, errors.Join(err, input.File.Close())
	}
	return object, nil
}

// closeObjects closes what the reads kept open; the filesystem cannot be unmounted before.
func (f MountedFiles) closeObjects() error {
	if object := f.lane.take(""); object != nil {
		return object.file.Close()
	}
	return nil
}

// objectLane keeps the object of the last read open. Without it each of many small copies would read its
// surroundings again, which a filesystem on Tape pays with motion. A nil lane keeps nothing.
type objectLane struct {
	mu   sync.Mutex
	kept *openObject
}

// take returns the kept object if it is the one at path, or any for an empty path, and closes another.
func (l *objectLane) take(path string) *openObject {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	object := l.kept
	if l.kept = nil; object != nil && path != "" && object.path != path {
		_ = object.file.Close()
		return nil
	}
	return object
}

// openObject is an object's open file, read from next on.
type openObject struct {
	lane   *objectLane
	path   string
	file   *os.File
	buffer *bufio.Reader
	next   uint64
	failed bool
}

// seek continues at offset, out of the buffer when it is there.
func (o *openObject) seek(offset uint64) error {
	if offset >= o.next && offset-o.next <= uint64(o.buffer.Buffered()) {
		_, err := o.buffer.Discard(int(offset - o.next))
		o.next = offset
		return err
	}
	if _, err := o.file.Seek(int64(offset), io.SeekStart); err != nil {
		return err
	}
	o.buffer.Reset(o.file)
	o.next = offset
	return nil
}

// Discard passes over n bytes by seeking, and returns io.EOF when the file ends before them.
func (o *openObject) Discard(n int64) (int64, error) {
	info, err := o.file.Stat()
	if err != nil {
		o.failed = true
		return 0, err
	}
	passed := min(n, max(info.Size()-int64(o.next), 0))
	if err := o.seek(o.next + uint64(passed)); err != nil {
		o.failed = true
		return 0, err
	}
	if passed < n {
		return passed, io.EOF
	}
	return passed, nil
}

func (o *openObject) Read(p []byte) (int, error) {
	n, err := o.buffer.Read(p)
	o.next += uint64(n)
	o.failed = o.failed || err != nil && err != io.EOF
	return n, err
}

// Close keeps the file for the next read, unless it failed or another one is kept.
func (o *openObject) Close() error {
	if o.lane != nil && !o.failed {
		o.lane.mu.Lock()
		defer o.lane.mu.Unlock()
		if o.lane.kept == nil || o.lane.kept == o {
			o.lane.kept = o
			return nil
		}
	}
	return o.file.Close()
}

// walkObjects lists the files packed in the member's data objects, voided ones excepted. An object that
// is gone holds none; one that cannot be read to its end is reported under its own path.
func (f MountedFiles) walkObjects(ctx context.Context, content func(read int), yield func(*InventoryEntry) error) error {
	for _, name := range f.objects {
		var refused error
		err := walkObject(ctx, f, name, content, func(entry *InventoryEntry) error {
			refused = yield(entry)
			return refused
		})
		switch {
		case refused != nil:
			return refused
		case err == nil || errors.Is(err, fs.ErrNotExist):
			continue
		case ctx.Err() != nil:
			return ctx.Err()
		}
		if err := yield(&InventoryEntry{Path: name, Err: err}); err != nil {
			return err
		}
	}
	return nil
}

func walkObject(ctx context.Context, objects objectReader, name string, content func(read int), yield func(*InventoryEntry) error) error {
	object, err := objects.OpenObject(ctx, &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: name}}, 0)
	if err != nil {
		return err
	}
	defer object.Close()
	_, err = framedtar.Walk(contextReader{ctx: ctx, Reader: object}, content, func(member *framedtar.WalkedMember) error {
		return yieldMember(member, func(offset uint64) *entity.StoragePosition {
			return tarPosition(&entity.TarMetadata{ObjectPath: name, OffsetBytes: offset})
		}, yield)
	})
	return err
}

// contextReader ends a long read with its context.
type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// Discard passes over n bytes, without reading them when the source can.
func (r contextReader) Discard(n int64) (int64, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if source, ok := r.Reader.(compression.Discarder); ok {
		return source.Discard(n)
	}
	return io.CopyN(io.Discard, r.Reader, n)
}

// yieldMember passes a member an inventory found to yield as the copy it holds; a voided one holds none.
// position returns the storage position of the member's first frame.
func yieldMember(member *framedtar.WalkedMember, position func(offset uint64) *entity.StoragePosition, yield func(*InventoryEntry) error) error {
	if member.Trailer.Void {
		return nil
	}
	stored := int64(member.Extent.Size())
	entry := &InventoryEntry{Path: member.Header.Name, Info: member.Header.Info, Storage: position(member.Extent.Start), StoredSize: &stored}
	entry.Storage.Metadata.Compression = string(member.Compression)
	entry.SHA256 = member.SHA256
	if member.Damage != nil {
		// The frames around the damaged one stay readable, so only this copy is unreadable.
		entry.Err = tarSettled(member.Damage)
	}
	return yield(entry)
}

// NewMemberSource returns the source of the copy at path from its stored bytes, which open returns from
// their first byte on: a series member keeps them in a data object, and a rebuild makes them.
func NewMemberSource(path string, stored int64, open func(context.Context) (io.ReadCloser, error)) SourceRef {
	return SourceRef{Content: &memberSource{path: path, stored: stored, open: open}}
}

// memberSource reads one copy of a Media series member. Each read positions by itself, so a failure ends
// only its copy, unless the whole device is gone.
type memberSource struct {
	path   string
	stored int64
	open   func(context.Context) (io.ReadCloser, error)
}

func (s *memberSource) Open(ctx context.Context) (_ fs.File, err error) {
	object, err := s.open(ctx)
	if err != nil {
		return nil, objectFailure(err)
	}
	member, err := framedtar.OpenMember(object, s.stored)
	if err == nil && member.Header().Name != s.path {
		err = fmt.Errorf("tar locator/header path mismatch, member=%q, %w", member.Header().Name, compression.ErrCorrupt)
	}
	if err != nil {
		return nil, objectFailure(errors.Join(err, object.Close()))
	}
	return &objectMember{MemberReader: member, object: object}, nil
}

// objectFailure returns a failure to read a copy as the engine receives it.
func objectFailure(err error) error {
	if IsReadUnavailable(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return tarSettled(err)
}

var _ transfer.XattrReader = (*objectMember)(nil)

// objectMember is the open copy of a memberSource.
type objectMember struct {
	*framedtar.MemberReader
	object io.Closer
	failed error
}

func (m *objectMember) Stat() (fs.FileInfo, error) { return m.Header().Info, nil }

func (m *objectMember) Xattrs() (map[string][]byte, error) { return m.Header().Xattrs, nil }

func (m *objectMember) Read(p []byte) (int, error) {
	n, err := m.MemberReader.Read(p)
	if err != nil && err != io.EOF {
		err = objectFailure(err)
		m.failed = err
	}
	return n, err
}

// Close counts the copy as read only once its trailer and last frame verify.
func (m *objectMember) Close() error {
	closeErr := m.object.Close()
	if m.failed != nil {
		return m.failed
	}
	trailer, err := m.Trailer()
	if err == nil && trailer.Void {
		err = fmt.Errorf("tar locator addresses a voided member, %w", compression.ErrCorrupt)
	}
	if err := errors.Join(err, closeErr); err != nil {
		return objectFailure(err)
	}
	return nil
}
