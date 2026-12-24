package media

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/sha256-simd"
	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/resource"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// seriesHeaderPath is the Media header's file on a Media with files; a tar Tape holds it in Tape file 0.
	seriesHeaderPath = entity.SeriesDirectory + "/header.tar.zst"
	// seriesHeaderName is the Media header's only tar member.
	seriesHeaderName = "yatm/series/header.json"
	// parityFrameBytes is the frame size of a parity shard's payload, whatever the frame size setting is, so
	// that a payload offset leads to its frame.
	parityFrameBytes = 16 << 20
)

// SeriesWrite makes a write that of a Media series member: the Media then takes tar objects only, in
// order, and one file at a time. A FORMAT starts a new member with its Media header and parity area.
type SeriesWrite struct {
	// Header holds the facts of a new member's Media header, to which the Backend adds the Media's kind,
	// identity and record policy and the parity shards. It is nil for an APPEND.
	Header *entity.SeriesMediaHeader
	// Parity is the new member's parity area, in its order.
	Parity []ParityShardWrite
	// ParityWritten, when set, receives the payload bytes of the parity area as they are written.
	ParityWritten func(bytes int64)
	// Register records a new member once its parity area is safe on the Media, with the place of each of
	// Parity, and returns the recorded Media. That is before the first data byte on a tar Tape and a Volume,
	// and in Finalize, after the unmount or the burn, on an LTFS Tape and a Disc.
	Register func(ctx context.Context, media *Descriptor, places []*entity.SeriesPlace) (*Descriptor, error)
	// Write is the number of this write within the member, from 1. It names the data object on a Media with
	// files, where an unrecorded object of that number makes it the next free one.
	Write uint64
	// DataBytes is how much the member's data area still takes. A file that does not fit stops the write as
	// a full Media does.
	DataBytes int64
	// Accepted takes the bytes of the data object the Media took, in order and with everything between and
	// after the files. The slice is valid only during the call. WriteResult.DataObject tells how many of them
	// the Media kept. A failure withholds the publication of the whole write.
	Accepted func(p []byte) error
	// AcceptedTurn is how much Accepted is best given at once: a turn of the disk it writes.
	AcceptedTurn int64
}

// ParityShardWrite is one parity shard of a new member's parity area.
type ParityShardWrite struct {
	// Header holds the facts of the shard header.
	Header *entity.ParityShardHeader
	// Payload returns the Header.PayloadBytes bytes of the payload, which must have its SHA-256.
	Payload io.Reader
	// Files yields the line, without its end, of each file the shard's data shards cover: a Position's record
	// in a Library JSONL backup.
	Files func(ctx context.Context, yield func(line []byte) error) error
}

// checkSeries refuses a write whose series facts do not match its Media: only a series write extends a
// member, and only a FORMAT starts one. media is the record of an APPEND's Media, nil without one; when
// it is a member, Continue supplies the series facts.
func (a *Attempt) checkSeries(ctx context.Context, format bool, media *Descriptor) (err error) {
	member := media != nil && media.Profile.GetSeries() != nil
	if member && !format && a.Series == nil && a.Continue != nil {
		if a.Series, err = a.Continue(ctx, media); err != nil {
			return err
		}
	}
	switch {
	case a.Series == nil && member:
		return errors.New("a Media series member takes only the writes of its series")
	case a.Series == nil:
		return nil
	case format != (a.Series.Header != nil):
		return errors.New("a FORMAT, and only a FORMAT, starts a Media series member with its Media header")
	case !format && !member:
		return errors.New("the Media is not a recorded Media series member")
	}
	return nil
}

// MemberFileBytes returns the most bytes of a data area that a write of choice needs for one file alone:
// its frames, the end blocks and, on a Tape with records of recordBytes, the fill of the last one. It
// assumes a modification time below a second, which takes a longer header, and counts no extended
// attributes, which are read with the content.
func MemberFileBytes(choice *Compression, recordBytes uint32, name string, size int64) (uint64, error) {
	var options framedtar.Options
	if choice != nil {
		options = framedtar.Options{Rule: choice.Rule, Stream: choice.Stream}
	}
	member, err := options.Bound(packedFile{name: name, size: size, modTime: time.Unix(0, 1)}.header())
	if err != nil {
		return 0, err
	}
	if recordBytes == 0 {
		return member + options.EndBound(), nil
	}
	return member + tapeClosure(int(recordBytes), options.EndBound()), nil
}

// seriesCapabilities is the access of every Media series member: its copies are tar members, which the
// engine reads and writes on one lane, and nothing in an object changes in place.
func seriesCapabilities() Capabilities {
	return Capabilities{Read: AccessSequential, Write: AccessSequential}
}

// objectOpener returns the next object of a write, which takes path on a Media with files and whose end
// blocks occupy at most endBytes. The object before it must have ended.
type objectOpener func(path string, endBytes uint64) (objectWriter, error)

// openTapeSeries prepares a member write on a tar Tape: header, parity shards and data object each become
// one Tape file.
func openTapeSeries(ctx context.Context, a *Attempt, device tarRecordDevice, options TarSessionOptions) (WriteSession, error) {
	info, err := checkTarOptions(device, options)
	if err != nil {
		return nil, err
	}

	// The data area ends at its limit even where the remaining capacity is unknown.
	if options.Capacity == nil {
		options.Capacity = &TarCapacityOptions{}
	}
	var object *tapeObject
	open := func(_ string, endBytes uint64) (_ objectWriter, err error) {
		if object == nil {
			object, err = newTapeObject(device, options, endBytes)
			return object, err
		}
		object = object.next(endBytes)
		return object, nil
	}

	// Each parity shard ends with its own filemark, so the member can be recorded before its data.
	buffer := newObjectBuffer(options.Buffer, options.Mode.MaximumBytes)
	places, err := a.writeParityArea(ctx, info.Descriptor, buffer, open)
	if err != nil {
		return nil, err
	}
	if info.Descriptor, err = a.register(ctx, info.Descriptor, places); err != nil {
		return nil, err
	}
	session, err := newTarWriteSession(info, buffer, options.Compression, options.Existing, options.Release, keeper{a.Series.Accepted, a.Series.AcceptedTurn}, func(endBytes uint64) (objectWriter, error) {
		if _, err := open("", endBytes); err != nil {
			return nil, err
		}
		object.capacity.bound(uint64(max(a.Series.DataBytes, 0)))
		return object, nil
	})
	if err != nil {
		return nil, err
	}
	session.series = true
	return session, nil
}

// seriesFiles keeps the objects of a member write as files below root.
type seriesFiles struct {
	root     string
	durable  bool
	capacity *tarCapacityBudget
	// parity are the finished objects before the data object: the Media header, then the parity shards.
	parity []*fileObject
}

// newSeriesFiles admits objects within available bytes, or within what observe reports when it is set.
func newSeriesFiles(root string, durable bool, available int64, observe func(context.Context) (*tape.CapacitySample, error)) (*seriesFiles, error) {
	options := &TarCapacityOptions{Initial: capacitySample(available), Observe: observe, Interval: filesystemInterval}
	capacity, err := newTarCapacityBudget(options, 0)
	return &seriesFiles{root: root, durable: durable, capacity: capacity}, err
}

// filesystemInterval is how often a member write asks a filesystem on Tape for its remaining space.
const filesystemInterval = 5 * time.Second

func capacitySample(remaining int64) *tape.CapacitySample {
	bytes := uint64(max(remaining, 0))
	return &tape.CapacitySample{RemainingBytes: &bytes, Quality: tape.CapacityEstimate}
}

func (f *seriesFiles) open(path string, endBytes uint64) (objectWriter, error) {
	object := f.next(path, endBytes)
	f.parity = append(f.parity, object)
	return object, nil
}

func (f *seriesFiles) next(path string, endBytes uint64) *fileObject {
	f.capacity.next(endBytes)
	f.capacity.start()
	return &fileObject{root: f.root, path: path, capacity: f.capacity, durable: f.durable}
}

// openFileSeries prepares a member write on a Media with files, or on the staging directory of a Disc. It
// returns the places of the parity shards of a new member: record it at once when a file is safe where
// it lies, and otherwise in the Session's settle. A nil existing is a Media that holds nothing.
func openFileSeries(ctx context.Context, a *Attempt, media *Descriptor, files *seriesFiles, record bool,
	existing func(string) (PathEntry, error), release func(context.Context) error,
) (*tarWriteSession, []*entity.SeriesPlace, error) {
	buffer := newObjectBuffer(a.Buffer, 1)
	places, err := a.writeParityArea(ctx, media, buffer, files.open)
	if err != nil {
		return nil, nil, err
	}
	if record {
		if media, err = a.register(ctx, media, places); err != nil {
			return nil, nil, err
		}
	}

	// An interrupted write leaves its object under a temporary name; nothing recorded is in it.
	if err := removeUnfinishedObjects(files.root); err != nil {
		return nil, nil, err
	}
	session, err := newTarWriteSession(sessionInfo{Descriptor: media, Caps: seriesCapabilities()}, buffer, a.Compression, existing, release, keeper{a.Series.Accepted, a.Series.AcceptedTurn},
		func(endBytes uint64) (objectWriter, error) {
			path, err := freeDataObject(files.root, a.Series.Write, a.Compression)
			if err != nil {
				return nil, err
			}
			object := files.next(path, endBytes)
			object.capacity.bound(uint64(max(a.Series.DataBytes, 0)))
			return object, nil
		})
	if err != nil {
		return nil, nil, err
	}
	session.series = true
	return session, places, nil
}

// removeUnfinishedObjects removes the temporary files an interrupted write left among the data objects.
func removeUnfinishedObjects(root string) error {
	directory := filepath.Join(root, entity.SeriesDirectory, "data")
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("list the data objects failed, %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".tmp_") {
			continue
		}
		if err := os.Remove(filepath.Join(directory, entry.Name())); err != nil {
			return fmt.Errorf("remove an unfinished data object failed, %w", err)
		}
	}
	return nil
}

// freeDataObject returns the path of the data object of a write, or of the next number no object holds:
// an object that was never recorded stays as it is.
func freeDataObject(root string, write uint64, choice *Compression) (string, error) {
	algorithm := compression.Zstd
	if choice != nil && choice.Stream.Algorithm != "" {
		algorithm = choice.Stream.Algorithm
	}
	for ; ; write++ {
		taken := false
		for _, held := range []compression.Algorithm{compression.Zstd, compression.LZ4} {
			_, err := os.Lstat(filepath.Join(root, dataObjectPath(write, held)))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return "", fmt.Errorf("inspect data object %d failed, %w", write, err)
			}
			taken = taken || err == nil
		}
		if !taken {
			return dataObjectPath(write, algorithm), nil
		}
	}
}

func dataObjectPath(write uint64, algorithm compression.Algorithm) string {
	return fmt.Sprintf("%s/data/%d.tar%s", entity.SeriesDirectory, write, strings.TrimPrefix(compression.Suffix(algorithm), ".yatm"))
}

// register records a new member; the member of an APPEND is recorded already.
func (a *Attempt) register(ctx context.Context, media *Descriptor, places []*entity.SeriesPlace) (*Descriptor, error) {
	if a.Series.Header == nil {
		return media, nil
	}
	registered, err := a.Series.Register(ctx, media, places)
	if err != nil {
		return nil, fmt.Errorf("record the Media series member failed, identity=%q, %w", media.Identity, err)
	}
	return registered, nil
}

// writeParityArea writes the Media header and the parity shards of a new member, each as one object of
// open, through buffer, and returns the places of the parity shards.
func (a *Attempt) writeParityArea(ctx context.Context, media *Descriptor, buffer []byte, open objectOpener) (places []*entity.SeriesPlace, err error) {
	series := a.Series
	if series.Header == nil {
		return nil, nil
	}

	// Complete the Media header with what only this Media and its parity area settle.
	header := proto.Clone(series.Header).(*entity.SeriesMediaHeader)
	header.MediaKind, header.MediaIdentity, header.Tar = media.Kind, media.Identity, media.Profile.GetTape().GetTar()
	header.ParityShards = nil
	for _, shard := range series.Parity {
		header.ParityShards = append(header.ParityShards, &entity.SeriesParityShard{
			Group: shard.Header.Group, Index: shard.Header.Index, SeriesNumber: header.SeriesNumber,
		})
	}
	content, err := seriesJSON(header)
	if err != nil {
		return nil, err
	}

	// The payload's Raw frames have one size; the JSON beside it compresses.
	options := framedtar.Options{
		Rule:   compression.NewRule(compression.Zstd, true, nil, []string{"json", "jsonl"}),
		Stream: compression.StreamOptions{Algorithm: compression.Zstd, FrameBytes: parityFrameBytes},
	}
	if a.Compression != nil {
		options.Stream.Workers = a.Compression.Stream.Workers
	}
	writer := &objectPacker{options: options, writtenAt: time.Unix(0, header.WrittenAtNs), buffer: buffer}
	if _, err := writer.write(ctx, open, seriesHeaderPath, packedBytes(seriesHeaderName, content)); err != nil {
		return nil, fmt.Errorf("write the Media header failed, %w", err)
	}

	// A file list is as long as its data shards have files, so it waits on disk for its size.
	if len(series.Parity) == 0 {
		return nil, nil
	}
	spool, err := resource.NewTemporaryDirectory(a.Work, "series-files-")
	if err != nil {
		return nil, fmt.Errorf("create the file list directory failed, %w", err)
	}
	defer func() { err = errors.Join(err, spool.Close()) }()
	for _, shard := range series.Parity {
		place, err := a.writeParityShard(ctx, writer, open, filepath.Join(spool.Directory, "files"), shard)
		if err != nil {
			return nil, fmt.Errorf("write parity shard %d of group %d failed, %w", shard.Header.Index, shard.Header.Group, err)
		}
		places = append(places, place)
	}
	return places, nil
}

func (a *Attempt) writeParityShard(ctx context.Context, writer *objectPacker, open objectOpener, spool string, shard ParityShardWrite) (*entity.SeriesPlace, error) {
	header, err := seriesJSON(shard.Header)
	if err != nil {
		return nil, err
	}
	sum, err := hex.DecodeString(shard.Header.PayloadSha256)
	if err != nil || len(sum) != sha256.Size {
		return nil, fmt.Errorf("the payload has no SHA-256, value=%q", shard.Header.PayloadSha256)
	}
	files, size, err := spoolLines(ctx, spool, shard.Files)
	if err != nil {
		return nil, fmt.Errorf("list the files of its data shards failed, %w", err)
	}
	defer files.Close()

	// The three members keep this order, so that the payload is found behind the shard header.
	directory := parityMemberDirectory(shard.Header)
	return writer.write(ctx, open, fmt.Sprintf("%s/parity/%d-%d.tar.zst", entity.SeriesDirectory, shard.Header.Group, shard.Header.Index),
		packedBytes(directory+"/header.json", header),
		packedFile{name: directory + "/payload", size: shard.Header.PayloadBytes, content: shard.Payload, sha256: sum, written: a.Series.ParityWritten},
		packedFile{name: directory + "/files.jsonl", size: size, content: files},
	)
}

// parityMemberDirectory is the directory of a parity shard's tar members, so that extracted shards lie
// beside each other.
func parityMemberDirectory(header *entity.ParityShardHeader) string {
	return fmt.Sprintf("yatm/series/parity/%d-%d", header.Group, header.Index)
}

// spoolLines writes the lines that list yields to a new file and returns it at its start with its size.
func spoolLines(ctx context.Context, filename string, list func(context.Context, func([]byte) error) error) (_ *os.File, _ int64, returnErr error) {
	file, err := os.Create(filename)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, file.Close())
		}
	}()
	lines, size := bufio.NewWriter(file), int64(0)
	if err := list(ctx, func(line []byte) error {
		size += int64(len(line)) + 1
		_, _ = lines.Write(line) // Flush returns the first failure
		return lines.WriteByte('\n')
	}); err != nil {
		return nil, 0, err
	}
	if err := lines.Flush(); err != nil {
		return nil, 0, err
	}
	_, err = file.Seek(0, io.SeekStart)
	return file, size, err
}

// seriesJSON encodes the facts of an on-Media header for people and programs: indented, with the field
// names of its message.
func seriesJSON(message proto.Message) ([]byte, error) {
	encoded, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("encode a Media series header failed, %w", err)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, encoded, "", "  "); err != nil {
		return nil, fmt.Errorf("encode a Media series header failed, %w", err)
	}
	return append(indented.Bytes(), '\n'), nil
}

// objectPacker writes objects of known files, all with one modification time.
type objectPacker struct {
	options   framedtar.Options
	writtenAt time.Time
	// buffer holds what waits for an object.
	buffer []byte
}

// packedFile is one file of a packed object, and its own fs.FileInfo.
type packedFile struct {
	name    string
	size    int64
	modTime time.Time
	content io.Reader
	// sha256, when set, is what the content must have.
	sha256 []byte
	// written, when set, receives the content bytes as they are written.
	written func(int64)
}

func packedBytes(name string, content []byte) packedFile {
	return packedFile{name: name, size: int64(len(content)), content: bytes.NewReader(content)}
}

func (f packedFile) Name() string       { return path.Base(f.name) }
func (f packedFile) Size() int64        { return f.size }
func (f packedFile) Mode() fs.FileMode  { return 0o644 }
func (f packedFile) ModTime() time.Time { return f.modTime }
func (f packedFile) IsDir() bool        { return false }
func (f packedFile) Sys() any           { return nil }

func (f packedFile) header() framedtar.Header { return framedtar.Header{Name: f.name, Info: f} }

// write packs files into the object that open returns for path and returns its place once the Media took
// all of it. The Media must have room for the whole object.
func (p *objectPacker) write(ctx context.Context, open objectOpener, path string, files ...packedFile) (*entity.SeriesPlace, error) {
	object, err := open(path, p.options.EndBound())
	if err != nil {
		return nil, err
	}
	written, err := p.pack(ctx, object, files)
	accepted, stop, finishErr := object.Finish(context.WithoutCancel(ctx), err == nil, err == nil)
	if err := errors.Join(err, finishErr); err != nil {
		return nil, err
	}
	if accepted < written {
		return nil, fmt.Errorf("the Media took %d of %d bytes, %w", accepted, written, stop)
	}
	return object.Place(), nil
}

// pack writes the frames of files and the end blocks to object and returns their length.
func (p *objectPacker) pack(ctx context.Context, object objectWriter, files []packedFile) (uint64, error) {
	var bound uint64
	for index := range files {
		files[index].modTime = p.writtenAt
		member, err := p.options.Bound(files[index].header())
		if err != nil {
			return 0, err
		}
		bound += member
	}
	if err := object.Begin(ctx); err != nil {
		return 0, err
	}
	if err := object.Reserve(bound); err != nil {
		return 0, err
	}

	// A failure of the object reaches the lane through the codec.
	sink := newObjectSink(ctx, p.buffer, object, keeper{})
	packer := framedtar.NewWriter(sink, p.options)
	defer func() {
		packer.Abort()
		_ = sink.end(true)
	}()
	chunks := make(chan []byte, packChunks)
	for range packChunks {
		chunks <- make([]byte, 1<<20)
	}
	for _, file := range files {
		if err := file.pack(ctx, packer, chunks); err != nil {
			return 0, fmt.Errorf("pack %q failed, %w", file.name, err)
		}
	}
	if err := packer.Close(); err != nil {
		return 0, err
	}
	err := sink.end(false)
	return sink.in, err
}

// packChunks is how many chunks of content a pack has: one is read while others are on their way.
const packChunks = 4

// pack writes one file as a member that holds its SHA-256, through chunks that the packer gives back.
func (f packedFile) pack(ctx context.Context, packer *framedtar.Writer, chunks chan []byte) error {
	member, err := packer.Open(f.header(), nil)
	if err != nil {
		return err
	}
	hash := sha256.New()
	for left := f.size; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := <-chunks
		n, err := io.ReadFull(f.content, chunk[:min(left, int64(len(chunk)))])
		if err != nil {
			return fmt.Errorf("read its content failed, missing=%d, %w", left, err)
		}
		hash.Write(chunk[:n])
		if err := member.WriteOwned(chunk[:n], func() { chunks <- chunk }); err != nil {
			return err
		}
		if f.written != nil {
			f.written(int64(n))
		}
		left -= int64(n)
	}

	// A file whose hash is known must be the one that was meant.
	sum := hash.Sum(nil)
	if f.sha256 != nil && !bytes.Equal(sum, f.sha256) {
		return fmt.Errorf("its content differs from its recorded SHA-256, want=%x have=%x", f.sha256, sum)
	}
	return member.Finish(sum)
}
