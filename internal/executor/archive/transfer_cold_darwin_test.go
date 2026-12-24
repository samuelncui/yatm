package archive_test

import "errors"

// evictFile is for Linux only.
func evictFile(string) error { return errors.New("cold reads need Linux") }
