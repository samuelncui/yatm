//go:build !darwin && !linux

package fileio

import "errors"

func renameExclusive(_, _ string) error { return errors.ErrUnsupported }
