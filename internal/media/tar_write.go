package media

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/compression"
	"github.com/samuelncui/yatm/internal/device/tape"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

// Go archive/tar bounds each special-header payload to 1 MiB. Apply the same bound
// to the complete encoded header chain before emission so our writer is readable.
const (
	tarMaxHeaderBytes = (1 << 20) + 1024
	// The accepted path bound remains independent of the engine's generic attribute limits.
	tarMaxPathBytes = 4 << 20
)

var _ WriteSession = (*tarWriteSession)(nil)

type tarWriteSession struct {
	sessionInfo
	device  tarRecordDevice
	namer   PathNamer
	options TarSessionOptions
	writer  *tar.Writer
	buffer  []byte
	ctx     context.Context
	// offset and accepted count bytes from the beginning of partition zero: every admitted byte and
	// the end of the records the drive accepted.
	offset, accepted uint64
	active           *tarContentWriter
	stop, unusable   error
	finalized        bool
	// opened reports that a member was admitted, so the Tape file holds archive bytes.
	opened          bool
	positionStarted bool
	// positionChecked reports a reported start position that the completion check compares against.
	positionChecked bool
	capacity        *tarCapacityBudget
	admissionStop   error

	// A compressed Tape file passes the tar stream through codec. Until the codec stops, its output
	// goroutine alone packs records (buffer, offset and accepted) and keeps its failure in frames.
	codec                     *compression.StreamWriter
	codecEnded, framesAdopted bool
	frames                    tarFrameState
	lastRun                   *tarFrameRun // the latest member whose end mark is queued
}

// tarFrameState is what the codec's output goroutine shares with the lane: the context for its record
// writes and the failure that stopped them.
type tarFrameState struct {
	mu             sync.Mutex
	ctx            context.Context
	stop, unusable error
}

// NewTarWriteSession wraps an already prepared, exclusively owned Tape file.
func NewTarWriteSession(device tarRecordDevice, options TarSessionOptions) (WriteSession, error) {
	// Validate the prepared stream and capacity policy before admitting archive bytes.
	info, err := checkTarOptions(device, options)
	if err != nil {
		return nil, err
	}
	if options.Compression != nil && compression.Suffix(options.Compression.Stream.Algorithm) == "" {
		return nil, errors.New("tar compression requires the zstd or lz4 algorithm")
	}
	capacity, err := newTarCapacityBudget(options.Capacity, options.Mode, options.Compression)
	if err != nil {
		return nil, err
	}
	s := &tarWriteSession{
		sessionInfo: info, device: device, options: options, offset: options.Offset, accepted: options.Offset,
		buffer: make([]byte, 0, options.Mode.MaximumBytes), capacity: capacity,
	}
	if s.options.Logger == nil {
		s.options.Logger = logrus.New()
	}
	s.writer = tar.NewWriter(s)
	s.namer.Existing = options.Existing
	if options.Compression != nil {
		s.codec = compression.NewStreamWriter(tarFrameSink{s}, options.Compression.Stream)
		s.writer = tar.NewWriter(s.codec)
	}
	s.capacity.start()
	return s, nil
}

func (s *tarWriteSession) ReservePaths(planned func(string, string) (bool, error)) {
	s.namer.Planned = planned
}

// Reservations has no open reservation: tar targets reserve nothing.
func (s *tarWriteSession) Reservations() *Reservations { return &Reservations{} }

func (s *tarWriteSession) Target(relative string, _ int64) (TargetRef, error) {
	if err := entity.ValidateRelativePath(relative); err != nil {
		return TargetRef{}, err
	}
	// The feeder constructs references concurrently; dynamic admission belongs to ordered Open.
	if s.finalized {
		return TargetRef{}, errors.New("tar write admission is closed")
	}
	name, err := s.namer.Resolve(relative, "")
	if err != nil {
		return TargetRef{}, err
	}
	return TargetRef{Content: &tarContentTarget{session: s, path: name}, MediaPath: name}, nil
}

type tarContentTarget struct {
	session *tarWriteSession
	path    string
	storage *entity.StoragePosition
	// run holds a compressed member's frames once Finish queued the end of the last one.
	run *tarFrameRun
}

// Position returns the member's storage and stored size after a successful Finish. A compressed
// member's position is final once the codec wrote its last frame, so it waits for that mark; a member
// whose last frame was never written ends past every record, which finalization excludes.
func (t *tarContentTarget) Position() (*entity.StoragePosition, *int64) {
	if t.run == nil {
		if t.storage == nil {
			return nil, nil
		}
		return proto.Clone(t.storage).(*entity.StoragePosition), nil
	}
	run, s := t.run, t.session
	select {
	case <-run.done:
	case <-s.codec.Done():
	}
	// Every member of a compressed Tape file is framed with the Session's algorithm.
	algorithm := string(s.options.Compression.Stream.Algorithm)
	select {
	case <-run.done:
		size := int64(run.end - run.start)
		position := tarStorage(s.options.TapeFile, run.start, run.end)
		position.Metadata.Compression = algorithm
		return position, &size
	default:
		// No mark runs once the codec is done, so the start is either marked or still zero.
		position := tarStorage(s.options.TapeFile, max(run.start, s.options.Offset), math.MaxUint64)
		position.Metadata.Compression = algorithm
		return position, nil
	}
}

func (t *tarContentTarget) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
	// Encode a bounded header with the standard writer before admitting the member.
	s := t.session
	if s.stop != nil {
		return nil, s.stop
	}
	if s.admissionStop != nil {
		return nil, s.admissionStop
	}
	if s.finalized || s.active != nil {
		return nil, errors.New("tar target lane is unavailable")
	}
	if err := ctx.Err(); err != nil {
		s.stop = err
		return nil, err
	}
	// A header refusal emits nothing and leaves the session usable, so it ends only this member.
	header, err := tarHeader(t.path, metadata)
	if err != nil {
		return nil, tarSettled(err)
	}
	encoded, err := tarHeaderBytes(header)
	if err != nil {
		return nil, tarSettled(err)
	}

	// Header/payload admission is serialized; no per-member device flush is performed.
	s.ctx = ctx
	s.frames.mu.Lock()
	s.frames.ctx = ctx
	s.frames.mu.Unlock()
	if err := s.beginPosition(ctx); err != nil {
		s.stop, s.unusable = err, err
		return nil, err
	}
	if s.stop != nil {
		return nil, s.stop
	}

	// Debit observed content and the already encoded PAX chain once, before its first byte; frames
	// reserve the most that plaintext can occupy.
	payload := uint64((header.Size + 511) / 512 * 512)
	memberBytes := uint64(encoded) + payload
	if s.codec != nil {
		algorithm := s.options.Compression.Stream.Algorithm
		memberBytes = compression.Bound(algorithm, uint64(encoded)) + compression.Bound(algorithm, payload)
	}
	if err := s.reserve(memberBytes); err != nil {
		if errors.Is(err, ErrTargetNoSpace) {
			s.admissionStop = errors.Join(err, ErrCapacityBoundary)
			return nil, s.admissionStop
		}
		if errors.Is(err, tape.ErrUncertain) {
			s.stop, s.unusable = err, err
		}
		return nil, err
	}
	s.opened = true
	w := &tarContentWriter{session: s, target: t, member: header, size: header.Size}
	if s.codec != nil {
		// The header chain opens a compressed frame; content the rule leaves as is follows in Raw frames.
		w.run = newTarFrameRun(s, memberBytes)
		steps := []func() error{
			func() error { return s.codec.SetRaw(false) },
			func() error { return s.codec.Mark(w.run.started) },
			func() error { return s.writer.WriteHeader(header) },
		}
		if !s.options.Compression.Rule.Content(header.Name, header.Size) {
			steps = append(steps, func() error { return s.codec.SetRaw(true) })
		}
		if err := s.framed(steps...); err != nil {
			return nil, err
		}
	} else {
		w.header = s.offset
		if err := s.writer.WriteHeader(header); err != nil {
			s.stop = err
			return nil, err
		}
	}
	s.active = w
	return w, nil
}

// reserve debits bytes before a member's first byte. In a compressed Tape file, members whose last
// frame is still queued hold their whole bound until it is written, so a refusal waits for them once
// and retries with what they released.
func (s *tarWriteSession) reserve(bytes uint64) error {
	err := s.capacity.reserve(bytes)
	if err == nil || s.lastRun == nil || !errors.Is(err, ErrTargetNoSpace) {
		return err
	}
	select {
	case <-s.lastRun.done:
	case <-s.codec.Done():
	}
	return s.capacity.reserve(bytes)
}

// tarFrameRun is one member's frames in a compressed Tape file. The codec marks where the first frame
// starts and the last one ends, counted from the beginning of partition zero; the end releases the
// reserved bound beyond the bytes they occupy.
type tarFrameRun struct {
	session    *tarWriteSession
	bound      uint64
	start, end uint64
	done       chan struct{} // closed once end is marked
}

func newTarFrameRun(s *tarWriteSession, bound uint64) *tarFrameRun {
	return &tarFrameRun{session: s, bound: bound, done: make(chan struct{})}
}

func (r *tarFrameRun) started(physical uint64) { r.start = r.session.options.Offset + physical }

func (r *tarFrameRun) ended(physical uint64) {
	r.end = r.session.options.Offset + physical
	if used := r.end - r.start; used < r.bound {
		// A failed release keeps the conservative debit; the budget's own failure stops admission.
		_ = r.session.capacity.release(r.bound - used)
	}
	close(r.done)
}

// framed runs codec steps in order and stops at the first failure, which it records.
func (s *tarWriteSession) framed(steps ...func() error) error {
	for _, step := range steps {
		if err := step(); err != nil {
			s.adoptFrames(err)
			return s.stop
		}
	}
	return nil
}

// adoptFrames records on the lane, once, the record failure the codec's output goroutine met. Without
// one, err, a failure of the codec itself or of the caller's step, becomes the stop.
func (s *tarWriteSession) adoptFrames(err error) {
	s.frames.mu.Lock()
	stop, unusable := s.frames.stop, s.frames.unusable
	s.frames.mu.Unlock()
	switch {
	case stop != nil && !s.framesAdopted:
		s.framesAdopted = true
		s.stop = joinErrors(s.stop, stop)
		s.unusable = joinErrors(s.unusable, unusable)
	case stop == nil && err != nil:
		s.stop = joinErrors(s.stop, err)
	}
}

// endFrames stops a running codec, writing what it holds unless abort is set, and adopts the failure
// its output goroutine met. The lane owns the record assembler again afterwards.
func (s *tarWriteSession) endFrames(abort bool) error {
	if s.codec == nil || s.codecEnded {
		return nil
	}
	s.codecEnded = true
	var err error
	if abort {
		s.codec.Abort()
	} else {
		err = s.codec.Close()
	}
	s.adoptFrames(err)
	if err != nil {
		return s.stop
	}
	return nil
}

func joinErrors(a, b error) error {
	switch {
	case a == nil:
		return b
	case b == nil || a == b:
		return a
	}
	return errors.Join(a, b)
}

// tarFrameSink packs a compressed Tape file's frames into records on the codec's output goroutine. A
// failure stops the codec, which writes nothing more, and waits in frames for the lane to adopt it.
type tarFrameSink struct{ s *tarWriteSession }

func (k tarFrameSink) Write(data []byte) (int, error) {
	f := &k.s.frames
	f.mu.Lock()
	ctx := f.ctx
	f.mu.Unlock()
	n, stop, unusable := k.s.pack(ctx, data)
	if stop != nil {
		f.mu.Lock()
		f.stop, f.unusable = stop, unusable
		f.mu.Unlock()
	}
	return n, stop
}

// tarHeaderBytes encodes a header chain with the standard writer and checks the readable envelope.
func tarHeaderBytes(header *tar.Header) (int, error) {
	var encoded bytes.Buffer
	if err := tar.NewWriter(&encoded).WriteHeader(header); err != nil {
		return 0, fmt.Errorf("encode tar member header failed, %w", err)
	}
	if encoded.Len() > tarMaxHeaderBytes {
		return 0, errors.New("tar member header exceeds supported metadata envelope")
	}
	return encoded.Len(), nil
}

func tarHeader(name string, metadata transfer.ContentMetadata) (*tar.Header, error) {
	// Keep portable ordinary-file metadata and validate its PAX representation before emission.
	if metadata.Info == nil || !metadata.Info.Mode().IsRegular() {
		return nil, errors.New("tar member requires regular file metadata")
	}
	if metadata.Info.Size() < 0 || metadata.Info.Size() > math.MaxInt64-511 {
		return nil, errors.New("tar member size exceeds the supported envelope")
	}
	if len(name) > tarMaxPathBytes || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return nil, errors.New("unsupported tar member path")
	}
	mode := metadata.Info.Mode()
	h := &tar.Header{
		Name: name, Typeflag: tar.TypeReg, Format: tar.FormatPAX, Size: metadata.Info.Size(),
		Mode: int64(mode.Perm()), ModTime: metadata.Info.ModTime(), PAXRecords: make(map[string]string),
	}
	// Standard tar permission bits encode Go's special mode flags separately from Perm.
	if mode&os.ModeSetuid != 0 {
		h.Mode |= 04000
	}
	if mode&os.ModeSetgid != 0 {
		h.Mode |= 02000
	}
	if mode&os.ModeSticky != 0 {
		h.Mode |= 01000
	}

	// The engine selects ordinary attributes; the codec owns only representable PAX keys.
	for key, value := range metadata.Xattrs {
		if err := checkTarXattrName(key); err != nil {
			return nil, err
		}
		h.PAXRecords["SCHILY.xattr."+key] = string(value)
	}
	return h, nil
}

func checkTarXattrName(name string) error {
	if len(name) == 0 || strings.ContainsAny(name, "\x00\n=") || !utf8.ValidString(name) {
		return fmt.Errorf("unsupported tar xattr name, name=%q", name)
	}
	return nil
}

// Write packs a plain Tape file's tar stream into records on the lane.
func (s *tarWriteSession) Write(data []byte) (int, error) {
	if s.stop != nil {
		return 0, s.stop
	}
	n, stop, unusable := s.pack(s.ctx, data)
	s.recordFailure(stop, unusable)
	return n, stop
}

// pack appends data to the record being filled and writes each full record; engine chunks share
// physical records across member boundaries. It returns the failure that stops the Tape file and,
// when it also withholds publication, the same failure as unusable, recording neither.
func (s *tarWriteSession) pack(ctx context.Context, data []byte) (used int, stop, unusable error) {
	for len(data) != 0 {
		if err := ctx.Err(); err != nil {
			return used, err, nil
		}
		n := min(len(data), cap(s.buffer)-len(s.buffer))
		if s.offset > math.MaxUint64-uint64(n) {
			return used, errors.New("tar stream byte offset overflow"), nil
		}
		s.buffer = append(s.buffer, data[:n]...)
		s.offset += uint64(n)
		used += n
		data = data[n:]
		if len(s.buffer) == cap(s.buffer) {
			if stop, unusable := s.flushRecord(ctx); stop != nil {
				return used, stop, unusable
			}
		}
	}
	return used, nil, nil
}

// recordFailure records a failure of pack or flushRecord on the lane.
func (s *tarWriteSession) recordFailure(stop, unusable error) {
	if stop != nil {
		s.stop = stop
	}
	if unusable != nil {
		s.unusable = unusable
	}
}

// writeRecord writes the full buffered record on the lane.
func (s *tarWriteSession) writeRecord() error {
	stop, unusable := s.flushRecord(s.ctx)
	s.recordFailure(stop, unusable)
	return stop
}

// flushRecord writes the full buffered record and advances accepted by a fully accepted one. It
// returns a failure like pack.
func (s *tarWriteSession) flushRecord(ctx context.Context) (stop, unusable error) {
	// Keep the host-known accepted byte counter bounded before admitting another command.
	if s.accepted > math.MaxUint64-uint64(len(s.buffer)) {
		err := errors.New("tar accepted record counter overflow")
		return err, err
	}

	// Only a known full record advances the contiguous physical acceptance boundary.
	recordBytes := len(s.buffer)
	result, err := s.device.Write(ctx, s.buffer)
	if !result.AcceptedKnown || result.Bytes != 0 && result.Bytes != len(s.buffer) {
		err = errors.Join(err, errors.New("tar record acceptance is unknown or partial"))
		return err, err
	}
	if result.Bytes == len(s.buffer) {
		s.accepted += uint64(result.Bytes)
		s.capacity.returned(uint64(result.Bytes))
	}
	s.buffer = s.buffer[:0]

	// Only an exclusive, qualified capacity warning can retain these accepted records for completion.
	if result.EarlyWarning && errors.Is(err, tape.ErrEarlyWarning) {
		remaining := int64(recordBytes - result.Bytes)
		if !tape.WriteWarning(err, remaining, s.options.Mode) || !tarCapacityStop(err, s.options.Mode) {
			return err, err
		}
		return errors.Join(ErrTargetNoSpace, err), nil
	}
	if err != nil {
		// A cancellation settled before or after one whole command leaves the accepted boundary known.
		if tape.OnlyCancellation(err) {
			return err, nil
		}
		return err, err
	}
	if result.Bytes == 0 {
		return io.ErrShortWrite, io.ErrShortWrite
	}
	return nil, nil
}

type tarContentWriter struct {
	session       *tarWriteSession
	target        *tarContentTarget
	member        *tar.Header
	header        uint64       // a plain member's first byte
	run           *tarFrameRun // a compressed member's frames
	size, written int64
	finished      bool
}

func (w *tarContentWriter) Write(data []byte) (int, error) {
	if w.finished {
		return 0, errors.New("tar member is finished")
	}
	s := w.session
	n, err := s.writer.Write(data)
	w.written += int64(n)
	if err != nil && s.codec != nil {
		// Only a failed codec stops the Tape file here; tar's own refusal reaches Finish as a short member.
		select {
		case <-s.codec.Done():
			s.adoptFrames(err)
			err = s.stop
		default:
		}
	}
	return n, err
}

func (w *tarContentWriter) Finish(cause error) error {
	// A source failure voids the member and keeps the archive; any other failure stops it without
	// synthesizing missing payload or submitting a suffix.
	if w.finished {
		return errors.New("tar member Finish called twice")
	}
	w.finished = true
	s := w.session
	s.active = nil
	if cause != nil || s.stop != nil || w.written != w.size {
		source := errors.Is(cause, transfer.ErrSourceRead)
		if cause == nil && s.stop == nil {
			cause = io.ErrUnexpectedEOF
		}
		if source && s.stop == nil && s.unusable == nil && s.ctx.Err() == nil {
			err := w.void()
			if err == nil {
				return tarSettled(cause)
			}
			cause = errors.Join(cause, err)
		}
		s.stop = errors.Join(s.stop, cause)
		return s.stop
	}
	if s.codec != nil {
		// The member's end is final once its last frame is written; the result owner waits for it.
		if err := s.framed(s.writer.Flush, func() error { return s.codec.Mark(w.run.ended) }); err != nil {
			return err
		}
		s.lastRun, w.target.run = w.run, w.run
		return nil
	}
	if err := s.writer.Flush(); err != nil {
		s.stop = err
		return err
	}

	// Successful framing exposes the member's bytes to the existing result owner; finalization
	// keeps it only when the drive accepted the record holding its last byte.
	w.target.storage = tarStorage(s.options.TapeFile, w.header, s.offset)
	return nil
}

// void completes a member whose source failed as GNU tar does: zero payload up to the header size and
// normal padding, then a zero-size member of the same name carrying tarVoidRecord. The member is
// never published. A failure here leaves the padded member possibly complete on Tape without its
// marker; the caller then stops the archive.
func (w *tarContentWriter) void() error {
	s := w.session
	zeros := make([]byte, min(w.size-w.written, int64(cap(s.buffer))))
	for remaining := w.size - w.written; remaining != 0; {
		n, err := s.writer.Write(zeros[:min(remaining, int64(len(zeros)))])
		remaining -= int64(n)
		if err != nil {
			return fmt.Errorf("pad tar member after a source failure failed, %w", s.framesFailed(err))
		}
	}
	if err := s.writer.Flush(); err != nil {
		return fmt.Errorf("pad tar member after a source failure failed, %w", s.framesFailed(err))
	}
	if s.codec != nil {
		// The padded member's frames end here, releasing its unused bound; the marker starts its own.
		if err := s.codec.Mark(w.run.ended); err != nil {
			return fmt.Errorf("pad tar member after a source failure failed, %w", s.framesFailed(err))
		}
		s.lastRun = w.run
	}

	// The marker is charged like any other header chain before its first byte.
	marker := &tar.Header{Name: w.member.Name, Typeflag: tar.TypeReg, Format: tar.FormatPAX, Mode: w.member.Mode,
		ModTime: w.member.ModTime, PAXRecords: map[string]string{tarVoidRecord: "1"}}
	encoded, err := tarHeaderBytes(marker)
	if err != nil {
		return err
	}
	bound := uint64(encoded)
	if s.codec != nil {
		bound = compression.Bound(s.options.Compression.Stream.Algorithm, bound)
	}
	if err := s.reserve(bound); err != nil {
		return fmt.Errorf("reserve tar void marker failed, %w", err)
	}
	if s.codec != nil {
		run := newTarFrameRun(s, bound)
		if err := s.framed(func() error { return s.codec.SetRaw(false) }, func() error { return s.codec.Mark(run.started) },
			func() error { return s.writer.WriteHeader(marker) }, func() error { return s.codec.Mark(run.ended) }); err != nil {
			return fmt.Errorf("write tar void marker failed, %w", err)
		}
		s.lastRun = run
		return nil
	}
	if err := s.writer.WriteHeader(marker); err != nil {
		return fmt.Errorf("write tar void marker failed, %w", err)
	}
	return nil
}

// framesFailed records the codec's failure when err came from a compressed Tape file's codec and
// returns the resulting stop; otherwise it returns err.
func (s *tarWriteSession) framesFailed(err error) error {
	if s.codec == nil {
		return err
	}
	s.adoptFrames(err)
	return s.stop
}

// completeTapeFile writes the closing filemark of the Tape file; terminated reports whether the
// end-of-archive blocks preceded it. The outcome is logged.
func (s *tarWriteSession) completeTapeFile(ctx context.Context, terminated bool) error {
	logger := s.options.Logger.WithContext(ctx)
	err := s.device.Filemarks(ctx, 1)
	switch err {
	case nil:
		logger.Infof("tar Tape file completed, end_of_archive=%t filemark=written", terminated)
	case tape.ErrEarlyWarning:
		logger.Warnf("tar Tape file completed, end_of_archive=%t filemark=written_at_early_warning", terminated)
	default:
		logger.WithError(err).Errorf("tar Tape file completion failed, end_of_archive=%t", terminated)
	}
	return err
}

func (s *tarWriteSession) Finalize(ctx context.Context, cause error) (*WriteResult, error) {
	// Settle issued capacity work before deciding whether this stream can complete.
	if s.finalized {
		return nil, errors.Join(ErrFinalizeUnusable, errors.New("tar session finalized twice"))
	}
	s.finalized = true
	s.ctx = ctx
	s.capacity.stop()
	if s.active != nil {
		s.stop = errors.Join(s.stop, io.ErrUnexpectedEOF)
	}
	if errors.Is(cause, tape.ErrUncertain) {
		s.unusable = errors.Join(s.unusable, cause)
	}

	// Device evidence the drive cannot confirm leaves no publishable result and adds no boundary.
	if s.unusable != nil {
		_ = s.endFrames(true)
		s.buffer = nil
		return nil, errors.Join(ErrFinalizeUnusable, s.unusable, s.options.Release(ctx))
	}

	// Cancellation or an independent failure interrupts the stream like a capacity stop: no further
	// payload or trailer, only the synchronized filemark over the fully accepted records. A file's
	// own failure never enters this cause; only an uninterrupted stream flushes its suffix.
	interrupted := cause != nil && !tarCapacityStop(cause, s.options.Mode) ||
		s.stop != nil && !tarCapacityStop(s.stop, s.options.Mode)
	terminated := false
	if s.stop == nil && !interrupted {
		if err := s.beginPosition(ctx); err != nil {
			s.stop, s.unusable = err, err
		}
		if s.stop == nil && s.opened {
			if err := s.closeArchive(); err != nil {
				s.stop = err
				if !tarCapacityStop(err, s.options.Mode) {
					s.unusable = joinErrors(s.unusable, err)
				}
			}
		}
		// Every Tape file ends with a full record in both record modes.
		if s.stop == nil && len(s.buffer) != 0 {
			s.padRecord()
		}
		terminated = s.stop == nil
	}
	// An interrupted compressed Tape file drops the frames not yet written; nothing more reaches the drive.
	_ = s.endFrames(true)
	s.buffer = nil

	// Physical completion and preparation cleanup are independent mandatory publication gates. A
	// Session that admitted no member wrote nothing, so it adds no archive end, padding or filemark.
	var completionErr error
	if s.unusable == nil && s.opened {
		completionErr = s.completeTapeFile(ctx, terminated)
		if completionErr == tape.ErrEarlyWarning {
			s.stop = errors.Join(s.stop, ErrTargetNoSpace, completionErr)
			completionErr = nil
		}
	}
	if s.unusable == nil && s.opened && completionErr == nil {
		completionErr = s.checkCompletedPosition(ctx)
	}
	releaseErr := s.options.Release(ctx)
	if err := errors.Join(s.unusable, completionErr, releaseErr); err != nil {
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}

	// Freeze only the accepted end; Archive already retains every member's staged position.
	accepted, file := s.accepted, s.options.TapeFile
	stop := s.stop
	if s.admissionStop != nil {
		stop = errors.Join(stop, s.admissionStop)
	}
	return &WriteResult{Media: s.Media(), Stop: stop,
		finalizeStorage: func(staged *entity.StoragePosition) (*entity.StoragePosition, error) {
			// Missing or inconsistent facts cannot be hidden as an ordinary incomplete tail.
			if staged == nil || staged.Metadata.GetTar() == nil {
				return nil, errors.New("tar staged member storage is missing")
			}
			locator := staged.Metadata.GetTar()
			if err := entity.ValidateTarMetadata(locator); err != nil {
				return nil, err
			}
			if locator.TapeFile != file || !bytes.Equal(staged.Order, entity.TarStorageOrder(locator)) {
				return nil, errors.New("tar staged member storage differs from the completed archive")
			}
			// A member survives exactly when the drive accepted the record holding its last byte.
			if locator.EndOffsetBytes > accepted {
				return nil, nil
			}
			return proto.Clone(staged).(*entity.StoragePosition), nil
		}}, nil
}

// closeArchive writes the end-of-archive blocks. A compressed Tape file puts them in a final
// compressed frame and waits until the codec has written every frame.
func (s *tarWriteSession) closeArchive() error {
	if s.codec == nil {
		return s.writer.Close()
	}
	s.frames.mu.Lock()
	s.frames.ctx = s.ctx
	s.frames.mu.Unlock()
	if err := s.framed(func() error { return s.codec.SetRaw(false) }, s.writer.Close); err != nil {
		return err
	}
	return s.endFrames(false)
}

// padRecord fills the final record: plain tar with zeros, a compressed Tape file with one padding
// frame, which runs through one more full record when the rest of this one cannot hold its header.
func (s *tarWriteSession) padRecord() {
	fill := cap(s.buffer) - len(s.buffer)
	if s.codec == nil {
		s.buffer = append(s.buffer, make([]byte, fill)...)
		_ = s.writeRecord()
		return
	}
	if fill < compression.MinPaddingBytes {
		fill += cap(s.buffer)
	}
	_, stop, unusable := s.pack(s.ctx, compression.AppendPadding(nil, fill))
	s.recordFailure(stop, unusable)
}

func tarCapacityStop(err error, mode tape.RecordMode) bool {
	// Only the known capacity/EW tree permits completion of accepted members.
	if err == ErrTargetNoSpace || err == transfer.ErrTargetNoSpace || err == ErrCapacityBoundary || err == tape.ErrEarlyWarning {
		return true
	}
	if failure, ok := err.(*tape.CommandError); ok {
		return tape.WriteWarning(failure, int64(failure.Response.Residual), mode)
	}

	// The engine and Archive preserve independent failures in either standard joins or multierror batches.
	var causes []error
	switch failure := err.(type) {
	case interface{ WrappedErrors() []error }:
		causes = failure.WrappedErrors()
	case interface{ Unwrap() []error }:
		causes = failure.Unwrap()
	case interface{ Unwrap() error }:
		return tarCapacityStop(failure.Unwrap(), mode)
	default:
		return false
	}
	if len(causes) == 0 {
		return false
	}
	for _, cause := range causes {
		if !tarCapacityStop(cause, mode) {
			return false
		}
	}
	return true
}

// beginPosition checks the drive's reported start, when it reports one, against the first object of
// the prepared Tape file before any content or trailer emission; it records nothing.
func (s *tarWriteSession) beginPosition(ctx context.Context) error {
	if s.positionStarted || s.options.Navigator == nil {
		return nil
	}
	s.positionStarted = true
	position, err := s.options.Navigator.Position(ctx)
	if tape.CleanUnsupported(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read tar start position failed, %w", err)
	}
	if position.Beginning && s.options.Offset != 0 || position.FileKnown && position.File != s.options.TapeFile {
		return errors.New("tar start position contradicts the prepared Tape file")
	}
	if position.BeyondEarlyWarning {
		s.stop = errors.Join(ErrTargetNoSpace, tape.ErrEarlyWarning)
	}
	if !position.ObjectKnown {
		return nil
	}
	if position.Partition != 0 {
		return errors.New("tar start position has an unsupported data partition")
	}
	object, _, known := entity.TarObject(s.options.TapeFile, s.options.Offset, uint32(s.options.Mode.MaximumBytes))
	if !known || position.Object != object {
		return errors.New("tar start position contradicts the prepared Tape file offset")
	}
	s.positionChecked = true
	return nil
}

// checkCompletedPosition checks the synchronized filemark once after a checked start.
func (s *tarWriteSession) checkCompletedPosition(ctx context.Context) error {
	if !s.positionChecked {
		return nil
	}
	// The filemark follows the accepted records, so the next object is the next Tape file's first.
	object, _, known := entity.TarObject(s.options.TapeFile+1, s.accepted, uint32(s.options.Mode.MaximumBytes))
	if !known || s.options.Navigator.AddressBits() == 32 && object > math.MaxUint32 {
		return nil
	}
	position, err := s.options.Navigator.Position(ctx)
	if tape.CleanUnsupported(err) || err == nil && !position.ObjectKnown {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read tar completed position failed, %w", err)
	}
	if position.Beginning || position.FileKnown && position.File != s.options.TapeFile+1 {
		return errors.New("tar completed position contradicts the completed Tape file")
	}
	if position.Partition != 0 || position.Object != object {
		return errors.New("tar completed position contradicts accepted records and filemark")
	}
	return nil
}
