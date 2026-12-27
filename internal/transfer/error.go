package transfer

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/samuelncui/yatm/internal/usertext"
)

var (
	// ErrTargetNoSpace identifies a target device that has no space left, including a linear
	// target whose capacity estimate refuses a file.
	ErrTargetNoSpace = usertext.With(fmt.Errorf("transfer: target has no space"), "The destination has no free space for this file. Make free space. Then start again.")
	// ErrTargetDropToReadonly identifies a target device that turned read-only.
	ErrTargetDropToReadonly = usertext.With(fmt.Errorf("transfer: target dropped to read-only"), "The destination became read-only. Check the destination device. Then start again.")
	// ErrTargetMetadata identifies a target that cannot hold the metadata of one file, such as an extended
	// attribute larger than its filesystem stores. The device itself still takes files.
	ErrTargetMetadata = usertext.With(fmt.Errorf("transfer: target has no room for the metadata of the file"), "The destination cannot hold the attributes of this file. Use a different filesystem.")
	// ErrNotStarted marks the result of an item that a stopped run gave back. The error it comes with is why the
	// run stopped, so it says nothing about the item, its source or its target.
	ErrNotStarted = fmt.Errorf("transfer: item was not started")
	// errTargetIO reports an I/O failure of one target. Unlike ErrTargetDropToReadonly it does
	// not describe the whole device, so it must not abort a target that is still writable.
	errTargetIO = fmt.Errorf("transfer: target has an I/O error")

	errorMapping = []errorPair{
		{from: syscall.ENOSPC, to: ErrTargetNoSpace},
		{from: syscall.EROFS, to: ErrTargetDropToReadonly},
		{from: syscall.EIO, to: errTargetIO},
	}
	abortErrors = []error{
		ErrTargetNoSpace,
		ErrTargetDropToReadonly,
	}
)

type errorPair struct {
	from error
	to   error
}

// notStarted is the reason a run stopped as the result of an item that it did not start.
type notStarted struct{ reason error }

func (e notStarted) Error() string        { return e.reason.Error() }
func (e notStarted) Unwrap() error        { return e.reason }
func (e notStarted) Is(target error) bool { return target == ErrNotStarted }

// NotStarted returns reason as the error of an item that a run gave back because it had stopped.
func NotStarted(reason error) error { return notStarted{reason} }

func mappingError(err error) error {
	if err == nil {
		return nil
	}

	// A cleanup error may have a different identity from the primary I/O failure. A source failure is reported
	// through its target too, and its EIO is that of the source; no read fails for lack of space or a
	// read-only device, so these stay the target's.
	for _, p := range errorMapping {
		if p.to == errTargetIO && errors.Is(err, ErrSourceRead) {
			continue
		}
		if errors.Is(err, p.from) && !errors.Is(err, p.to) {
			err = errors.Join(p.to, err)
		}
	}

	return err
}

// endReason is what the failure that ended a target says of its device. Only that concerns the files after it:
// the rest names the path of the failed file, and a failure of its source beside it.
func endReason(err error) error {
	if errors.Is(err, ErrTargetDropToReadonly) {
		return ErrTargetDropToReadonly
	}
	return ErrTargetNoSpace
}

func checkErrorAbort(err error) bool {
	for _, e := range abortErrors {
		if errors.Is(err, e) {
			return true
		}
	}

	return false
}

// metadataError tells metadata that a target cannot hold apart from a full device. A filesystem answers
// ENOSPC to an extended attribute above its own limit too, 4 KiB on LTFS and one block on ext4, however empty
// it is. The content of the file is written by then, and a device that is really full refuses the content of
// the next file, so the error is this file's own and no longer matches ENOSPC.
func metadataError(err error) error {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.E2BIG) {
		return fmt.Errorf("%w, %v", ErrTargetMetadata, err)
	}
	return err
}
