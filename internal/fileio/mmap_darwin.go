package fileio

// prefetch leaves read-ahead of a mapping to the kernel on macOS.
func prefetch([]byte) error { return nil }
