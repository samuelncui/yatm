package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/library"
	"github.com/samuelncui/yatm/internal/transfer"
	"github.com/samuelncui/yatm/internal/usertext"
)

// VerifyObservedContent reads actual bytes when satisfying a Restore from an existing output.
// The caller has already observed filename as an ordinary file. Within an attempt the read takes its
// turns on the disk like the attempt's other reads.
func (e *Executor) VerifyObservedContent(ctx context.Context, filename string) (*entity.ExpectedFile, error) {
	var options []transfer.Option
	if settings, err := JobExecutionSettings(ctx); err == nil {
		options = e.TransferOptions(settings, NewBuffers(settings))
	}

	// One caller-owned item carries the content facts back through the results callback.
	source := &observedHash{filename: filename}
	engine, err := transfer.NewStream(ctx, source.accept, append(options, transfer.WithHashPolicy(transfer.HashReadRefresh))...)
	if err != nil {
		return nil, err
	}
	submitErr := engine.Submit(source)
	closeErr := engine.Close()

	// The item's own validation failure is the finding; the run merely stopped because of it.
	if err := source.failure(); err != nil {
		return nil, err
	}
	if err := errors.Join(submitErr, closeErr); err != nil {
		return nil, err
	}
	result := source.expected()
	if result == nil {
		return nil, fmt.Errorf("the transfer engine returned no content facts")
	}
	return result, nil
}

// observedHash is one observed file as a transfer item. It is pure data for the pipeline: everything
// it learns about its own outcome arrives through the results callback.
type observedHash struct {
	filename string

	lock   sync.Mutex
	result *entity.ExpectedFile
	err    error
}

// Source returns the exact file the engine reads.
func (s *observedHash) Source() string { return s.filename }

// Targets is empty: this item is hashed without being written anywhere.
func (s *observedHash) Targets() []string { return nil }

// accept records the content facts the engine actually read. The callback performs no persistence, so it
// never returns a cancellation error.
func (s *observedHash) accept(results []transfer.Result) error {
	for _, result := range results {
		s.complete(result)
	}
	return nil
}

// complete records the item's outcome, which its caller reads after the run ends.
func (s *observedHash) complete(result transfer.Result) {
	if result.Err != nil {
		s.fail(result.Err)
		return
	}
	signature, err := entity.NewFileSignature(result.SHA256, result.Size)
	if err != nil {
		s.fail(err)
		return
	}
	mtime, err := entity.Nanoseconds(result.ModTime)
	if err != nil {
		s.fail(err)
		return
	}

	s.lock.Lock()
	defer s.lock.Unlock()
	s.result = &entity.ExpectedFile{Signature: signature, SizeBytes: result.Size,
		Mode: uint32(result.Mode), MtimeNs: mtime}
}

func (s *observedHash) fail(err error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.err == nil {
		s.err = err
	}
}

func (s *observedHash) failure() error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.err
}

func (s *observedHash) expected() *entity.ExpectedFile {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.result
}

// CaptureOriginals prepares bounded batches in input order, omitting Files without originals.
// All other observation and admission failures stop preparation.
func (e *Executor) CaptureOriginals(ctx context.Context, ids []int64, yield func(int64, string, *entity.ExpectedFile) error) error {
	tracker := NewTracker()
	for start := 0; start < len(ids); start += 256 {
		if err := e.captureOriginalBatch(ctx, tracker, ids[start:min(start+256, len(ids))], yield); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) captureOriginalBatch(ctx context.Context, tracker *Tracker, ids []int64, yield func(int64, string, *entity.ExpectedFile) error) error {
	// Share catalog reads and source validation while preserving each leaf's physical observation.
	facts, err := e.lib.ReadFileFacts(ctx, ids, false, false)
	if err != nil {
		return err
	}
	locations := make(map[int64]*library.Location)
	parents := make(map[fileParentGuardKey]*LocationDirectoryReader)
	var order []int64
	groups := make(map[int64][]*library.ObservedEntry)
	infos := make(map[int64]os.FileInfo)
	filenames := make(map[int64]string)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := facts[id]
		if row == nil || row.Original == nil || infos[id] != nil {
			continue
		}
		original := row.Original

		// Validate each source once in this batch; explicit originals do not apply user Ignore.
		location := locations[original.LocationID]
		if location == nil {
			location, err = e.lib.GetLocation(ctx, original.LocationID)
			if err != nil {
				return err
			}
			if _, err := e.CheckLocation(location); err != nil {
				return err
			}
			locations[location.ID] = location
			order = append(order, location.ID)
		}

		// Reuse the directory reader's parent guard and compiled rules for sibling leaves.
		if err := entity.ValidateRelativePath(original.Path); err != nil {
			return err
		}
		parent := path.Dir(original.Path)
		if parent == "." {
			parent = ""
		}
		key := fileParentGuardKey{locationID: location.ID, parent: parent}
		reader := parents[key]
		if reader == nil {
			reader, err = e.PrepareLocationDirectory(location, parent)
			if err != nil {
				return err
			}
			parents[key] = reader
		}
		full := filepath.Join(reader.full, path.Base(original.Path))
		observed, err := Lstat(full)
		if err != nil {
			return err
		}
		if !reader.Allowed(path.Base(original.Path), observed.IsDir()) {
			return ErrAccessExcluded
		}
		if !observed.Mode().IsRegular() {
			return usertext.With(fmt.Errorf("original is not an ordinary file"), "The original of %q is not a regular file. Scan its Location, and create the Job again.", original.Path)
		}

		// Carry this same observation into shared identity admission and optional hashing.
		entry, err := locationEntry(location.ID, original.Path, observed)
		if err != nil {
			return err
		}
		item, err := selectedFileObservation(tracker, location, entry.Reference, observed)
		if err != nil {
			return err
		}
		position := item.Position()
		position.FileID = id
		groups[location.ID] = append(groups[location.ID], position)
		infos[id], filenames[id] = observed, full
	}

	// Admission owns unchanged-content matching and one transaction per observed Location batch.
	originals := make(map[int64]*library.FileLocation, len(ids))
	for _, id := range order {
		rows, err := e.lib.AdmitObservations(ctx, id, groups[id])
		if err != nil {
			return err
		}
		for _, original := range rows {
			originals[original.FileID] = original
		}
	}

	// Return recorded facts in selection order; unknown content stays unknown until a copy reads it.
	for _, id := range ids {
		original := originals[id]
		if original == nil {
			continue
		}
		expected := &entity.ExpectedFile{FileId: id, Signature: original.Signature, SizeBytes: original.Size,
			Mode: original.Mode, MtimeNs: original.MtimeNS, OriginalLocationId: original.LocationID}
		if err := yield(id, filenames[id], expected); err != nil {
			return err
		}
	}
	return nil
}
