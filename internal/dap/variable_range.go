package dap

import "fmt"

// A positive stride partitions a known interval into at most 100 ordered
// children. Division before multiplication keeps every stride representable.
type (
	rangeStride int64
	sourceRange struct{ offset, length int64 }
)

const scopeFanout = 100

func newRangeStride(length, directLimit int64) rangeStride {
	if length <= directLimit {
		return 0
	}

	stride := int64(scopeFanout)
	for (length-1)/stride >= scopeFanout {
		stride *= scopeFanout
	}

	return rangeStride(stride)
}

func (s rangeStride) count(length int64) int64 {
	if s == 0 {
		return length
	}

	return 1 + (length-1)/int64(s)
}

func (s rangeStride) interval(index, length int64) sourceRange {
	offset := index * int64(s)

	return sourceRange{offset: offset, length: min(int64(s), length-offset)}
}

func (r sourceRange) label(base int64) string {
	first := base + r.offset

	return fmt.Sprintf("[%d–%d]", first, first+(r.length-1))
}
