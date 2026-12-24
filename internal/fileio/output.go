package fileio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Output owns a destination descriptor and, when staged, its exclusive temporary path.
// Owners hand it off sequentially; callers must wait for all users before discarding it.
// A direct device has a File and Path but no Temporary, so cleanup never removes it.
type Output struct {
	File      *os.File
	Path      string
	Temporary string
}

// NewOutput creates an open temporary named .tmp_* in the destination's directory.
func NewOutput(path string) (*Output, error) {
	// Successful allocation transfers both the descriptor and the path to this owner.
	file, err := os.CreateTemp(filepath.Dir(path), ".tmp_*")
	if err != nil {
		return nil, err
	}
	return &Output{File: file, Path: path, Temporary: file.Name()}, nil
}

// Close releases the descriptor once, including when closing it fails.
func (o *Output) Close() error {
	// A failed close must not leave a descriptor that a later cleanup attempts to close again.
	if o.File == nil {
		return nil
	}
	file := o.File
	o.File = nil
	return file.Close()
}

// Commit closes the descriptor and replaces Path, retaining ownership on rename failure. Without
// overwrite an existing Path refuses the rename with an error that wraps fs.ErrExist.
func (o *Output) Commit(overwrite bool) error {
	// Publication must not proceed when the descriptor could not be closed.
	if err := o.Close(); err != nil {
		return err
	}
	if o.Temporary == "" {
		return nil
	}

	// Only a successful replacement relinquishes the temporary path.
	rename := os.Rename
	if !overwrite {
		rename = renameNoOverwrite
	}
	if err := rename(o.Temporary, o.Path); err != nil {
		return err
	}
	o.Temporary = ""
	return nil
}

// Discard closes the descriptor and removes its temporary, retaining any failed removal.
func (o *Output) Discard() error {
	// Attempt removal even after a close failure, retaining both errors.
	err := o.Close()
	if o.Temporary == "" {
		return err
	}
	if removeErr := remove(o.Temporary); removeErr != nil {
		return errors.Join(err, removeErr)
	}
	o.Temporary = ""
	return err
}

// CleanupError identifies an owned temporary that could not be removed.
type CleanupError struct {
	Path string
	Err  error
}

func (e *CleanupError) Error() string {
	return fmt.Sprintf("cleanup owned temporary %q failed, %v", e.Path, e.Err)
}

func (e *CleanupError) Unwrap() error { return e.Err }

// remove removes only a path the caller already owns through successful allocation.
func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &CleanupError{Path: path, Err: err}
	}
	return nil
}
