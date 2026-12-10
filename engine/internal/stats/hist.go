package stats

import "math/bits"

// Histogram layout: values below 2*subCount nanoseconds map one to one onto
// buckets; above that, every power of two is split into subCount buckets.
const (
	subBits    = 5
	subCount   = 1 << subBits
	numBuckets = 1024

	// maxShift is the largest power-of-two shift that still fits.
	maxShift = numBuckets/subCount - 2
	// maxTrackable is the first value that no longer fits a regular bucket
	// (64 << 30 ns, about 68.7s); it and everything above land in the last
	// bucket.
	maxTrackable = int64(2*subCount) << maxShift

	// displayBuckets caps the number of buckets in a Snapshot.
	displayBuckets = 40
)

// bucketIndex returns the histogram bucket for a latency in nanoseconds.
func bucketIndex(ns int64) int {
	if ns <= 0 {
		return 0
	}
	if ns >= maxTrackable {
		return numBuckets - 1
	}
	shift := bits.Len64(uint64(ns)) - (subBits + 1)
	if shift < 0 {
		shift = 0
	}
	return shift*subCount + int(ns>>shift)
}

// bucketLower returns the inclusive lower bound of bucket i in nanoseconds.
// bucketLower(numBuckets) is the exclusive upper bound of the last bucket.
func bucketLower(i int) int64 {
	if i < 2*subCount {
		return int64(i)
	}
	shift := i/subCount - 1
	mant := int64(i - shift*subCount)
	return mant << shift
}

// bucketUpper returns the exclusive upper bound of bucket i in nanoseconds.
func bucketUpper(i int) int64 { return bucketLower(i + 1) }

// bucketMid returns the value used to represent bucket i.
func bucketMid(i int) int64 {
	lo := bucketLower(i)
	return lo + (bucketUpper(i)-lo)/2
}

// quantile returns the q-quantile (0 < q <= 1) of a histogram whose bucket
// counts sum to total, clamped to the exact maximum maxNs. A rank that falls
// in the last bucket (latencies of maxTrackable and above, about 68.7s) has
// no usable midpoint and reports maxNs, the exact maximum.
func quantile(hist *[numBuckets]uint64, total uint64, maxNs int64, q float64) int64 {
	if total == 0 {
		return 0
	}
	rank := uint64(q * float64(total))
	if float64(rank) < q*float64(total) {
		rank++
	}
	if rank < 1 {
		rank = 1
	}
	if rank > total {
		rank = total
	}
	var seen uint64
	for i := range hist {
		seen += hist[i]
		if seen >= rank {
			if i == numBuckets-1 {
				return maxNs
			}
			v := bucketMid(i)
			if v > maxNs {
				v = maxNs
			}
			return v
		}
	}
	return maxNs
}
