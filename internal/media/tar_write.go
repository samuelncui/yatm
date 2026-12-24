package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/transfer/framedtar"
	"google.golang.org/protobuf/proto"
)

var _ WriteSession = (*tarWriteSession)(nil)

// tarWriteSession packs the files of one write into one framed PAX tar object. Its lane, the engine's
// ordered target lane, encodes members through packer, whose output goroutine writes their frames to
// object.
type tarWriteSession struct {
	sessionInfo
	namer   PathNamer
	options framedtar.Options
	packer  *framedtar.Writer
	object  objectWriter
	sink    *objectSink
	// release returns the device once the object has ended.
	release func(context.Context) error
	// settle, when set, runs after a successful release to confirm what the Media holds: it returns the
	// accepted length of the object, never more than accepted, and completes result. cause is everything
	// that ended the write early.
	settle func(ctx context.Context, cause error, result *WriteResult, accepted uint64) (uint64, error)
	// series makes the result report the data object of a Media series member.
	series bool
	active *tarContentWriter
	last   *framedtar.Member // the latest member whose last frame is queued
	first  *framedtar.Member // the first member that is not voided
	// stop ends the object without its end blocks, and admissionStop only refuses further members.
	stop, admissionStop error
	// opened reports that a member was admitted, so the object holds archive bytes.
	opened, finalized bool
}

// NewTarWriteSession wraps an already prepared, exclusively owned Tape file.
func NewTarWriteSession(device tarRecordDevice, options TarSessionOptions) (WriteSession, error) {
	// Validate the prepared stream and capacity policy before admitting archive bytes.
	info, err := checkTarOptions(device, options)
	if err != nil {
		return nil, err
	}
	buffer := newObjectBuffer(options.Buffer, options.Mode.MaximumBytes)
	session, err := newTarWriteSession(info, buffer, options.Compression, options.Existing, options.Release, keeper{}, func(endBytes uint64) (objectWriter, error) {
		return newTapeObject(device, options, endBytes)
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

// newTarWriteSession packs files into the object that open returns, given the most bytes its end blocks
// occupy, through buffer. keep takes what the Media accepted of it.
func newTarWriteSession(info sessionInfo, buffer []byte, choice *Compression, existing func(string) (PathEntry, error),
	release func(context.Context) error, keep keeper, open func(endBytes uint64) (objectWriter, error),
) (_ *tarWriteSession, err error) {
	info.Caps.Buffered = true
	s := &tarWriteSession{sessionInfo: info, release: release}
	s.namer.Existing = existing
	if choice != nil {
		s.options = framedtar.Options{Rule: choice.Rule, Stream: choice.Stream}
	}
	if err := s.options.Check(); err != nil {
		return nil, err
	}
	if s.object, err = open(s.options.EndBound()); err != nil {
		return nil, err
	}
	s.sink = newObjectSink(context.Background(), buffer, s.object, keep)
	s.packer = framedtar.NewWriter(s.sink, s.options)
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
	// member is set once Finish queued the member's last frame.
	member *framedtar.Member
}

// Position returns the member's storage and stored size after a successful Finish. They are final once
// the codec wrote its last frame, so Position waits for it; a member whose last frame was never written
// reaches beyond everything the Media accepts, which finalization excludes.
func (t *tarContentTarget) Position() (*entity.StoragePosition, *int64) {
	if t.member == nil {
		return nil, nil
	}
	extent, written := t.member.Extent()
	if !written {
		stored := int64(math.MaxInt64)
		return t.session.object.Position(0), &stored
	}
	position, stored := t.session.object.Position(extent.Start), int64(extent.Size())
	position.Metadata.Compression = string(t.member.Compression())
	return position, &stored
}

func (t *tarContentTarget) Open(ctx context.Context, metadata transfer.ContentMetadata) (transfer.ContentWriter, error) {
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
	header := framedtar.Header{Name: t.path, Info: metadata.Info, Xattrs: metadata.Xattrs}
	if err := header.Encode(); err != nil {
		return nil, tarSettled(err)
	}
	bound, err := s.options.Bound(header)
	if err != nil {
		return nil, tarSettled(err)
	}

	// Debit the most the member's frames can occupy once, before its first byte.
	s.sink.use(ctx)
	if err := s.object.Begin(ctx); err != nil {
		s.stop = err
		return nil, err
	}
	if err := s.reserve(bound); err != nil {
		if errors.Is(err, ErrTargetNoSpace) {
			s.admissionStop = errors.Join(err, ErrCapacityBoundary)
			return nil, s.admissionStop
		}
		return nil, err
	}
	s.opened = true
	member, err := s.packer.Open(header, func(extent framedtar.Extent) {
		if used := extent.Size(); used < bound {
			s.object.Release(bound - used)
		}
	})
	if err != nil {
		s.stop = err
		return nil, err
	}
	s.active = &tarContentWriter{target: t, ctx: ctx, member: member}
	return s.active, nil
}

// reserve debits bytes before a member's first byte. Members whose last frame is still queued hold their
// whole bound until it is written, so a refusal waits for them once and retries with what they released.
func (s *tarWriteSession) reserve(bytes uint64) error {
	err := s.object.Reserve(bytes)
	if err == nil || s.last == nil || !errors.Is(err, ErrTargetNoSpace) {
		return err
	}
	s.last.Extent()
	return s.object.Reserve(bytes)
}

type tarContentWriter struct {
	target   *tarContentTarget
	ctx      context.Context
	member   *framedtar.Member
	finished bool
}

func (w *tarContentWriter) WriteOwned(data []byte, release func()) error {
	if w.finished {
		release()
		return errors.New("tar member is finished")
	}
	return w.member.WriteOwned(data, release)
}

func (w *tarContentWriter) Finish(sha256 []byte, cause error) error {
	if w.finished {
		return errors.New("tar member Finish called twice")
	}
	w.finished = true
	s := w.target.session
	s.active = nil

	// Complete content ends the member; its extent is final once its last frame is written, and the
	// result owner waits for it.
	if cause == nil {
		if err := w.member.Finish(sha256); err != nil {
			s.stop = err
			return err
		}
		s.last, w.target.member = w.member, w.member
		if s.first == nil {
			s.first = w.member
		}
		return nil
	}

	// A source failure voids the member, which is never published, and keeps the object. Any other failure
	// stops the object without synthesizing missing payload.
	if errors.Is(cause, transfer.ErrSourceRead) && w.ctx.Err() == nil {
		err := w.member.Void()
		if err == nil {
			s.last = w.member
			return tarSettled(cause)
		}
		cause = errors.Join(cause, fmt.Errorf("void tar member after a source failure failed, %w", err))
	}
	s.stop = cause
	return cause
}

func (s *tarWriteSession) Finalize(ctx context.Context, cause error) (*WriteResult, error) {
	if s.finalized {
		return nil, errors.Join(ErrFinalizeUnusable, errors.New("tar session finalized twice"))
	}
	s.finalized = true
	s.sink.use(ctx)
	if s.active != nil {
		s.stop = errors.Join(s.stop, io.ErrUnexpectedEOF)
	}

	// Only an object that nothing or a full Media ended gets its queued frames and end blocks. Any other
	// stop, a cancellation included, drops the frames not yet written. A file's own failure never enters
	// this cause.
	complete := s.stop == nil && (cause == nil || s.object.Full(cause))
	if complete {
		s.stop = s.object.Begin(ctx)
	}
	if complete = complete && s.stop == nil && s.opened; complete {
		s.stop = s.packer.Close()
		if err := s.sink.end(s.stop != nil); s.stop == nil {
			s.stop = err
		}
		complete = s.stop == nil
	} else {
		s.packer.Abort()
		_ = s.sink.end(true) // the object reports what stopped it
	}

	// Physical completion and cleanup are independent mandatory publication gates, and only a Media that is
	// released can be settled.
	// What was not kept beside the Media counts as not written.
	accepted, stop, finishErr := s.object.Finish(ctx, complete, s.sink.keepErr == nil && s.keeps(math.MaxUint64))
	finishErr = errors.Join(finishErr, s.sink.keepErr)
	releaseErr := s.release(ctx)
	if errors.Is(s.stop, stop) {
		stop = nil // the lane met it already
	}
	result := &WriteResult{Media: s.Media(), Stop: errors.Join(s.stop, stop, s.admissionStop)}
	var settleErr error
	if s.settle != nil && releaseErr == nil {
		accepted, settleErr = s.settle(ctx, errors.Join(cause, s.stop, finishErr), result, accepted)
	}
	if err := errors.Join(finishErr, releaseErr, settleErr); err != nil {
		if errors.Is(err, ErrFinalizeUnusable) {
			return nil, err
		}
		return nil, errors.Join(ErrFinalizeUnusable, err)
	}
	if s.series && s.keeps(accepted) {
		result.DataObject = &entity.SeriesDataObject{Place: s.object.Place(), LengthBytes: int64(accepted)}
	}

	// Freeze only the accepted length; Archive already retains every member's staged position.
	result.finalizeStorage = func(staged *entity.StoragePosition, stored *int64) (*entity.StoragePosition, error) {
		// Missing or inconsistent facts cannot be hidden as an ordinary incomplete tail.
		offset, err := s.object.Offset(staged)
		if err != nil {
			return nil, err
		}
		if stored == nil || *stored <= 0 {
			return nil, errors.New("tar staged member has no stored size")
		}
		// A member survives exactly when the Media accepted its last byte.
		if size := uint64(*stored); size > accepted || offset > accepted-size {
			return nil, nil
		}
		return proto.Clone(staged).(*entity.StoragePosition), nil
	}
	return result, nil
}

// keeps reports whether the object's first accepted bytes hold a member that can be published. The codec
// must have stopped.
func (s *tarWriteSession) keeps(accepted uint64) bool {
	if s.first == nil {
		return false
	}
	extent, written := s.first.Extent()
	return written && extent.End <= accepted
}
