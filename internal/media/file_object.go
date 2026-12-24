package media

import "syscall"

// onlyFull reports whether every cause of err is a full filesystem or a reached capacity boundary.
func onlyFull(err error) bool {
	return everyCause(err, func(cause error) (known, decided bool) {
		return true, capacityBoundary(cause) || filesystemFull(cause)
	})
}

// filesystemFull reports whether err itself says that a filesystem or a quota has no space.
func filesystemFull(err error) bool { return err == syscall.ENOSPC || err == syscall.EDQUOT }
