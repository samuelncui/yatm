package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"

	"github.com/samuelncui/yatm/internal/usertext"
)

func (t *transfer) readContent() {
	// Every exit closes both data channels, releases the source turn and starts one source Close.
	defer func() {
		if value := recover(); value != nil {
			t.readErr = t.copyer.fatalPanic("source reader", value)
		}
		t.turn.close()
		// An Open error or panic still releases writers waiting for observed metadata.
		if t.sourceReady != nil {
			t.sourceReadyOnce.Do(func() { close(t.sourceReady) })
		}
		// A content source decides whether its failure ends the stream; a native source's failure
		// reaches the content target's Finish, which decides for the target side.
		if t.job.contentSource != nil && t.readErr != nil && !errors.Is(t.readErr, ErrMemberSettled) {
			t.stopEndpoint(t.readErr)
		}
		close(t.chunks)
		if t.hashes != nil {
			close(t.hashes)
		}
		close(t.readDone)
		go t.copyer.wrap(func() {
			defer close(t.sourceDone)
			defer func() {
				if value := recover(); value != nil {
					t.sourceErr = t.copyer.fatalPanic("source close", value)
				}
			}()
			t.sourceErr = t.sourceFailure(t.job.finishSource())
			if t.job.contentSource != nil && !errors.Is(t.sourceErr, ErrMemberSettled) {
				t.stopEndpoint(t.sourceErr)
			}
		})
	}()
	if !t.wait(t.readTurn) || t.noContent {
		return
	}

	// Observe the acquired file once before allowing any output allocation or header emission.
	if t.job.contentSource != nil {
		var file fs.File
		var err error
		panicErr := t.copyer.protectCall("ContentSource.Open", func() {
			file, err = t.job.contentSource.Open(t.copyer.ctx)
		})
		t.job.reader = file
		// Only the source's own failures are tagged; a stop or a panic is not the source's.
		err = errors.Join(t.sourceFailure(err), panicErr, t.copyer.ctx.Err())
		if err == nil && file == nil {
			err = t.sourceFailure(fmt.Errorf("content source returned no file"))
		}
		if err == nil {
			var metadata ContentMetadata
			panicErr = t.copyer.protectCall("content source metadata", func() {
				metadata.Info, err = file.Stat()
				err = errors.Join(t.sourceFailure(err), t.copyer.ctx.Err())
				if err != nil {
					return
				}
				if attrs, ok := file.(XattrReader); ok {
					metadata.Xattrs, err = attrs.Xattrs()
					err = errors.Join(t.sourceFailure(err), t.copyer.ctx.Err())
					if err != nil {
						return
					}
				}
				t.job.metadata, err = snapshotContentMetadata(metadata)
				err = t.sourceFailure(err)
			})
			err = errors.Join(err, panicErr, t.copyer.ctx.Err())
		}
		if err != nil {
			t.readErr, t.job.itemError = err, err
			return
		}
		t.job.stat = contentStat(t.job.metadata)
		t.sourceReadyOnce.Do(func() { close(t.sourceReady) })
		if t.job.stat.size == 0 {
			return
		}
	}

	// A decoder starts with the source's read turn, so prepared items hold no decoder state.
	if t.job.decode != nil {
		if t.readErr = t.decodeSource(); t.readErr != nil {
			return
		}
	}

	// A native source reads in turns of its disk. A decoder's reads take their turns beneath it, so no
	// turn waits for decoding.
	if t.job.contentSource == nil && t.job.decode == nil && t.job.stat != nil {
		t.turn = t.copyer.turns.source(t.job.path, t.job.stat.info)
	}

	// Quota-limited short blocks are not EOF; only the actual reader outcome ends content.
	var offset int64
	for !t.stopped() {
		n, done, err := t.readChunk(offset)
		offset += int64(n)
		if err != nil {
			t.readErr = err
			return
		}
		if done {
			t.readErr = t.checkLength(offset, true)
			return
		}
	}
	t.readErr = t.stoppedError()
}

// readChunk reads the next chunk at offset and hands it to the consumers. It returns how much it read
// and whether the content ended.
func (t *transfer) readChunk(offset int64) (int, bool, error) {
	chunk, want, readDone, err := t.nextChunk(offset)
	if err != nil {
		return 0, false, err
	}
	defer chunk.release()
	if t.stopped() {
		readDone()
		return 0, false, t.stoppedError()
	}
	n, err := t.fill(chunk.data[:want], readDone)
	// A decoder's own unexpected EOF is a decode failure, and a settled one is the member's failure;
	// neither is the end of content.
	done := (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) &&
		!errors.Is(err, ErrEncodedContent) && !errors.Is(err, ErrMemberSettled)
	if err != nil && !done {
		return 0, false, t.sourceFailure(err)
	}
	if n == 0 {
		return 0, done, nil
	}
	if err := t.checkLength(offset+int64(n), false); err != nil {
		return 0, false, err
	}

	// Hash and target consumers own independent references to the same immutable bytes. A consumer that is
	// behind can keep the file waiting until every file before it is written, so the disk goes to the others
	// first: one of them may need it to let the consumers go on.
	chunk.data = chunk.data[:n]
	consumers := [2]chan *chunkBuffer{t.chunks, t.hashes}
	for _, dst := range consumers {
		if dst == nil {
			continue
		}
		reference := chunk.retain()
		select {
		case dst <- reference:
			continue
		default:
			t.turn.release()
		}
		select {
		case dst <- reference:
		case <-t.stop:
			reference.release()
			return n, false, t.stoppedError()
		case <-t.copyer.hardStop:
			reference.release()
			return n, false, t.stoppedError()
		}
	}
	return n, done, nil
}

// checkLength holds every source to the size its file was described with: the result, a member's header, the
// space of an output and the signature entry all state it. Content of another length, such as that of a log
// that grew since, is the source's failure, although the source itself reports a plain end. The consumers get
// what a file that became shorter still held, and nothing beyond the size.
func (t *transfer) checkLength(read int64, ended bool) error {
	size := t.job.stat.size
	if read == size || (read < size && !ended) {
		return nil
	}
	if t.job.decode != nil {
		return t.sourceFailure(fmt.Errorf("%w, decoded size differs from declared size %d", ErrEncodedContent, size))
	}
	if read > size {
		return t.sourceFailure(usertext.With(fmt.Errorf("content size mismatch, the source grew beyond the expected %d bytes", size), "This file is larger than YATM expected. Possibly a program changed it during the read. Check the file."))
	}
	return t.sourceFailure(usertext.With(fmt.Errorf("content size mismatch, read=%d, expected=%d: %w", read, size, io.ErrUnexpectedEOF), "This file is shorter than YATM expected. Possibly it is damaged, or a program changed it. Check the file."))
}

// fill reads the next len(p) bytes and ends the read's part in a shared turn at once, also when the source
// panics, so that no file waits for its consumers within the turn it shares.
func (t *transfer) fill(p []byte, readDone func()) (int, error) {
	defer readDone()
	return io.ReadFull(t.job.reader, p)
}

// nextChunk returns the buffer of the next read, how much to read, and what ends the read's part in a
// shared turn, to call once the read is over. Backing is owned before reading; no turn is held while
// waiting for it.
func (t *transfer) nextChunk(offset int64) (*chunkBuffer, int, func(), error) {
	eof := t.job.stat != nil && offset >= t.job.stat.size
	if t.turn != nil && !eof {
		return t.scheduledChunk(offset)
	}

	// The read that finds the end of the content needs no turn.
	t.turn.release()
	want, err := t.ahead.wait(t.job.order, t.start+offset, batchSize, eof, t.stop)
	if err != nil {
		return nil, 0, nil, err
	}
	chunk, err := t.ahead.acquire(t.job.order, t.stop)
	return chunk, want, func() {}, err
}

// decodeSource wraps the native reader in the item's decoder. A failed start leaves the native
// reader in place, so source Close still releases the descriptor; a started decoder is closed
// with it, and any native read failure it already met surfaces on its first Read.
func (t *transfer) decodeSource() error {
	source := &decodedSource{native: t.copyer.turns.decoded(t.job, t.stop)}
	var err error
	panicErr := t.copyer.protectCall("item source decoder", func() { source.decoded, err = t.job.decode(nativeSource{source}) })
	switch {
	case panicErr != nil:
		return panicErr
	case err != nil:
		if failure := source.readFailure(); failure != nil {
			return t.sourceFailure(failure)
		}
		return t.sourceFailure(fmt.Errorf("%w, start decoder failed, %w", ErrEncodedContent, err))
	case source.decoded == nil:
		return t.sourceFailure(fmt.Errorf("source decoder returned no reader"))
	}
	t.job.reader = source
	return nil
}

// decodedSource reads an item decoder's plaintext and keeps decoder failures apart from the
// native source's own read errors. It closes the decoder before the native reader.
type decodedSource struct {
	decoded io.ReadCloser
	native  io.ReadCloser

	// A decoder may read its source on another goroutine.
	lock    sync.Mutex
	readErr error
}

// nativeSource is the native reader an item decoder consumes; it records the first read error.
type nativeSource struct{ source *decodedSource }

func (r nativeSource) Read(data []byte) (int, error) {
	n, err := r.source.native.Read(data)
	if err != nil && err != io.EOF {
		r.source.lock.Lock()
		if r.source.readErr == nil {
			r.source.readErr = err
		}
		r.source.lock.Unlock()
	}
	return n, err
}

func (s *decodedSource) readFailure() error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.readErr
}

func (s *decodedSource) Read(data []byte) (int, error) {
	n, err := s.decoded.Read(data)
	if err == nil {
		return n, nil
	}
	if failure := s.readFailure(); failure != nil {
		return n, failure
	}
	if err == io.EOF {
		return n, err
	}
	return n, fmt.Errorf("%w, %w", ErrEncodedContent, err)
}

func (s *decodedSource) Close() (err error) {
	// The native descriptor is released even when the decoder's Close panics.
	defer func() { err = errors.Join(err, s.native.Close()) }()
	// A native read failure keeps its identity here too, as in Read.
	if closeErr := s.decoded.Close(); closeErr != nil {
		if failure := s.readFailure(); failure != nil {
			return failure
		}
		err = fmt.Errorf("%w, close decoder failed, %w", ErrEncodedContent, closeErr)
	}
	return err
}

// sourceFailure marks a source failure with ErrSourceRead once, keeping the cause's identity. A
// context error after the run was cancelled is a stop, not a failure, so it is not tagged; a
// source's own deadline while the run continues is its failure.
func (t *transfer) sourceFailure(err error) error {
	if err == nil || errors.Is(err, ErrSourceRead) {
		return err
	}
	if t.copyer.ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	return fmt.Errorf("%w, %w", ErrSourceRead, err)
}
