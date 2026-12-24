package fileio

import "syscall"

// prefetchMaxSize is the largest mapping whose whole content is faulted in when it opens.
const prefetchMaxSize = 16 * 1024 * 1024

// linuxPrefetchAdvice is the advice a file that fits the prefetch window receives. An madvise call
// takes exactly one advice: these are values, not flag bits, so `MADV_SEQUENTIAL|MADV_WILLNEED` is
// simply `MADV_WILLNEED` and the sequential hint would be dropped. The read is sequential and the
// whole mapping should be faulted in up front, so both are issued, one per call.
var linuxPrefetchAdvice = []int{syscall.MADV_SEQUENTIAL, syscall.MADV_WILLNEED}

// madvise is a variable so a test can drive the prefetch failure path.
var madvise = syscall.Madvise

// prefetch asks the kernel to read a small mapping ahead in sequence.
func prefetch(data []byte) error {
	if len(data) > prefetchMaxSize {
		return nil
	}
	for _, advice := range linuxPrefetchAdvice {
		if err := madvise(data, advice); err != nil {
			return err
		}
	}
	return nil
}
