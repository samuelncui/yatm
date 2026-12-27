package tape

import "slices"

// wrapDeviation bounds how far a full wrap's object count may differ from the median of its partition's
// full wraps, as a fraction 1/wrapDeviation of that median. docs/architecture/read-planning.md, Wrap
// Evenness, gives the reason for the value.
const wrapDeviation = 200

// FullWraps returns how many logical objects each full wrap holds, from the consecutive endpoints of one
// partition. The last endpoint is the end of data inside a partial wrap, which is not counted.
func FullWraps(endpoints []WrapEndpoint) []uint64 {
	if len(endpoints) < 2 {
		return nil
	}
	lengths := make([]uint64, len(endpoints)-1)
	low := uint64(0)
	for index := range lengths {
		lengths[index] = endpoints[index].Object - low
		low = endpoints[index].Object
	}
	return lengths
}

// MedianWrap returns the median of nonempty full-wrap object counts.
func MedianWrap(lengths []uint64) uint64 {
	sorted := slices.Sorted(slices.Values(lengths))
	median := sorted[len(sorted)/2]
	if len(sorted)%2 == 0 {
		before := sorted[len(sorted)/2-1]
		median = before + (median-before)/2
	}
	return median
}

// UnevenWrap returns the index of the first full wrap whose object count is too far from the median for
// linear interpolation, or -1 when there is none.
func UnevenWrap(lengths []uint64) int {
	if len(lengths) == 0 {
		return -1
	}
	median := MedianWrap(lengths)
	return slices.IndexFunc(lengths, func(length uint64) bool {
		return max(length, median)-min(length, median) > median/wrapDeviation
	})
}
