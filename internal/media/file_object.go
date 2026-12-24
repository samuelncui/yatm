package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/samuelncui/yatm/entity"
	"github.com/samuelncui/yatm/internal/fileio"
)

var _ objectWriter = (*fileObject)(nil)

// fileObject writes one object as a file below the root of a mounted filesystem or a staging directory.
// The file has a temporary name until it ends, so a file under the object's path is one that ended.
type fileObject struct {
	root, path string
	capacity   *tarCapacityBudget
	// durable syncs the file before it takes its path; without it only the unmount makes it safe.
	durable bool

	output  *fileio.Output
	file    io.Writer // the output's descriptor
	written uint64
	// stop is what ended the file early, and unusable the failure that withholds publication.
	stop, unusable error
}

func (o *fileObject) Place() *entity.SeriesPlace {
	return &entity.SeriesPlace{Place: &entity.SeriesPlace_Path{Path: o.path}}
}

func (o *fileObject) Position(offset uint64) *entity.StoragePosition {
	return tarPosition(&entity.TarMetadata{ObjectPath: o.path, OffsetBytes: offset})
}

func (o *fileObject) Offset(position *entity.StoragePosition) (uint64, error) {
	locator := position.GetMetadata().GetTar()
	if locator == nil {
		return 0, errors.New("tar staged member storage is missing")
	}
	if locator.ObjectPath != o.path || !bytes.Equal(position.Order, entity.TarStorageOrder(locator)) {
		return 0, errors.New("tar staged member storage differs from the completed object")
	}
	return locator.OffsetBytes, nil
}

// Begin has nothing to check: the file appears with its first member.
func (o *fileObject) Begin(context.Context) error { return nil }

func (o *fileObject) Reserve(bytes uint64) error {
	if err := o.capacity.reserve(bytes); err != nil || o.output != nil {
		return err
	}

	// Create the file beside its final path.
	filename, err := resolveTargetPath(o.root, o.path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		return fmt.Errorf("create the directory of object %q failed, %w", o.path, err)
	}
	if o.output, err = fileio.NewOutput(filename); err != nil {
		return fmt.Errorf("create object %q failed, %w", o.path, err)
	}
	o.file = o.output.File
	return nil
}

// Release keeps the conservative debit when the budget refuses it.
func (o *fileObject) Release(bytes uint64) { _ = o.capacity.release(bytes) }

func (o *fileObject) Full(err error) bool { return onlyFull(err) }

// onlyFull reports whether every cause of err is a full filesystem or a reached capacity boundary.
func onlyFull(err error) bool {
	return everyCause(err, func(cause error) (known, decided bool) {
		return true, capacityBoundary(cause) || filesystemFull(cause)
	})
}

// filesystemFull reports whether err itself says that a filesystem or a quota has no space.
func filesystemFull(err error) bool { return err == syscall.ENOSPC || err == syscall.EDQUOT }

// Unit is one byte.
func (o *fileObject) Unit() int { return 1 }

func (o *fileObject) Write(ctx context.Context, data []byte) (int, error) {
	if o.stop != nil {
		return 0, o.stop
	}
	if err := ctx.Err(); err != nil {
		return 0, o.fail(err, true)
	}

	// Whatever the filesystem took stays in the object, the part before a full filesystem included.
	n, err := o.file.Write(data)
	o.written += uint64(n)
	o.capacity.returned(uint64(n))
	switch {
	case err == nil:
		return n, nil
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return n, o.fail(errors.Join(ErrTargetNoSpace, err), true)
	default:
		return n, o.fail(fmt.Errorf("write object %q failed, %w", o.path, err), false)
	}
}

// fail stops the object. Unless what the filesystem took is still known, it also withholds publication.
func (o *fileObject) fail(err error, known bool) error {
	o.stop = err
	if !known {
		o.unusable = err
	}
	return err
}

func (o *fileObject) Finish(_ context.Context, _, keep bool) (accepted uint64, stop, err error) {
	o.capacity.stop()
	if o.output == nil {
		return 0, o.stop, nil
	}

	// An object that holds nothing worth keeping, or an unknown part, leaves the Media.
	if o.unusable != nil || !keep {
		return 0, o.stop, errors.Join(o.unusable, o.output.Discard())
	}

	// The path appears once the bytes are safe, and is safe itself before the object counts as written.
	if err := o.commit(); err != nil {
		return 0, o.stop, errors.Join(fmt.Errorf("complete object %q failed, %w", o.path, err), o.output.Discard())
	}
	return o.written, o.stop, nil
}

func (o *fileObject) commit() error {
	if o.durable {
		if err := o.output.File.Sync(); err != nil {
			return err
		}
	}
	if err := o.output.Commit(false); err != nil || !o.durable {
		return err
	}

	// The object's directories may be as new as the object.
	for directory := filepath.Dir(o.path); ; directory = filepath.Dir(directory) {
		if err := syncDirectory(filepath.Join(o.root, directory)); err != nil {
			return err
		}
		if directory == "." {
			return nil
		}
	}
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
