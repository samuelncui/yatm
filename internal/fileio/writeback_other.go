//go:build !linux

package fileio

import "os"

// Writeback leaves the range to the kernel; only Linux can write one range to the disk and wait for it.
func Writeback(*os.File, int64, int64) error { return nil }
