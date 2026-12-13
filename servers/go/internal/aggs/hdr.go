package aggs

import (
	"math"
	"math/bits"
	"sort"
)

// HdrHistogram implements org.HdrHistogram.DoubleHistogram / AbstractHistogram
// semantics as used by OpenSearch's HdrPercentilesAggregator and
// HdrPercentileRanksAggregator, using sparse bucket storage in O(1) memory
// relative to the number of recorded values.
type HdrHistogram struct {
	subBucketHalfCountMagnitude uint32
	subBucketHalfCount          uint64
	subBucketCount              uint64
	subBucketMask               uint64
	leadingZeroCountBase        uint32
	countsArrayLength           int64
	internalRatio               int64

	low        float64
	high       float64
	ratio      float64
	hasNonZero bool
	totalCount int64
	counts     map[int64]int64
}

// NewHdrHistogram creates a DoubleHistogram with sigDigits in [0, 5]
// (OpenSearch default is 3).
func NewHdrHistogram(sigDigits int) *HdrHistogram {
	if sigDigits < 0 {
		sigDigits = 0
	}
	if sigDigits > 5 {
		sigDigits = 5
	}
	largest := uint64(2)
	for i := 0; i < sigDigits; i++ {
		largest *= 10
	}
	var m uint32
	for (uint64(1) << m) < largest {
		m++
	}
	subBucketHalfCountMagnitude := m - 1
	subBucketCount := uint64(1) << m
	subBucketHalfCount := subBucketCount / 2
	subBucketMask := subBucketCount - 1

	// deriveInternalHighestToLowestValueRatio(2) -> 8
	internalRatio := int64(1) << (64 - bits.LeadingZeros64(2) + 1)
	h := &HdrHistogram{
		subBucketHalfCountMagnitude: subBucketHalfCountMagnitude,
		subBucketHalfCount:          subBucketHalfCount,
		subBucketCount:              subBucketCount,
		subBucketMask:               subBucketMask,
		leadingZeroCountBase:        64 - m,
		internalRatio:               internalRatio,
		counts:                      make(map[int64]int64),
	}
	h.updateCountsArrayLength()
	h.setRange(math.Pow(2, 800), math.Pow(2, 800)*float64(internalRatio))
	return h
}

func (h *HdrHistogram) updateCountsArrayLength() {
	integerValueRange := int64(h.subBucketHalfCount) * h.internalRatio
	highest := integerValueRange - 1
	smallest := int64(h.subBucketCount)
	var buckets int64 = 1
	for smallest <= highest {
		smallest <<= 1
		buckets++
	}
	h.countsArrayLength = (buckets + 1) * int64(h.subBucketHalfCount)
}

func (h *HdrHistogram) setRange(low, high float64) {
	h.low = low
	h.high = high
	h.ratio = low / float64(h.subBucketHalfCount)
}

func (h *HdrHistogram) bucketIndexFor(value uint64) int32 {
	return int32(h.leadingZeroCountBase) - int32(bits.LeadingZeros64(value|h.subBucketMask))
}

func (h *HdrHistogram) countsIndex(value int64) int64 {
	u := uint64(value)
	bucketIdx := h.bucketIndexFor(u)
	subBucketIdx := u >> uint(bucketIdx)
	return ((int64(bucketIdx) + 1) << h.subBucketHalfCountMagnitude) +
		(int64(subBucketIdx) - int64(h.subBucketHalfCount))
}

func (h *HdrHistogram) valueFromIndex(index int64) int64 {
	bucketIdx := (index >> h.subBucketHalfCountMagnitude) - 1
	subBucketIdx := (index & (int64(h.subBucketHalfCount) - 1)) + int64(h.subBucketHalfCount)
	if bucketIdx < 0 {
		subBucketIdx -= int64(h.subBucketHalfCount)
		bucketIdx = 0
	}
	return subBucketIdx << uint(bucketIdx)
}

func (h *HdrHistogram) sizeOfEquivalentValueRange(value int64) int64 {
	bucketIdx := h.bucketIndexFor(uint64(value))
	return int64(1) << uint(bucketIdx)
}

func (h *HdrHistogram) lowestEquivalentValue(value int64) int64 {
	bucketIdx := h.bucketIndexFor(uint64(value))
	subBucketIdx := int64(uint64(value) >> uint(bucketIdx))
	return subBucketIdx << uint(bucketIdx)
}

func (h *HdrHistogram) highestEquivalentValue(value int64) int64 {
	return h.lowestEquivalentValue(value) + h.sizeOfEquivalentValueRange(value) - 1
}

// RecordValue records a non-negative finite double value.
func (h *HdrHistogram) RecordValue(value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return
	}
	if value == 0 {
		h.counts[0]++
		h.totalCount++
		return
	}
	if !h.hasNonZero {
		// Place low at the largest power of 2 <= value.
		_, exp := math.Frexp(value)
		low := math.Ldexp(1, exp-1)
		h.setRange(low, low*float64(h.internalRatio))
		h.hasNonZero = true
	} else {
		if value < h.low {
			// Shift low down by 2^shift while keeping high >= current high.
			var shift uint
			newLow := h.low
			for value < newLow {
				newLow /= 2
				shift++
			}
			// Expand internalRatio by 2^shift so existing buckets remain in range.
			if shift < 50 && h.internalRatio < (int64(1)<<50) {
				h.internalRatio <<= shift
				h.updateCountsArrayLength()
			}
			h.setRange(newLow, newLow*float64(h.internalRatio))
			// Remap existing sparse buckets in O(num_buckets).
			remapped := make(map[int64]int64, len(h.counts))
			for idx, c := range h.counts {
				if idx == 0 {
					remapped[0] += c
					continue
				}
				v := h.valueFromIndex(idx)
				shiftedV := v << shift
				newIdx := h.countsIndex(shiftedV)
				remapped[newIdx] += c
			}
			h.counts = remapped
		}
		for value >= h.high {
			if h.internalRatio < (int64(1) << 50) {
				h.internalRatio <<= 1
				h.updateCountsArrayLength()
				h.setRange(h.low, h.low*float64(h.internalRatio))
			} else {
				break
			}
		}
	}

	iv := int64(value * (1.0 / h.ratio))
	idx := h.countsIndex(iv)
	h.counts[idx]++
	h.totalCount++
}

func (h *HdrHistogram) sortedIndices() []int64 {
	indices := make([]int64, 0, len(h.counts))
	for idx := range h.counts {
		indices = append(indices, idx)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	return indices
}

// ValueAtPercentile returns the value at percentile in [0, 100].
func (h *HdrHistogram) ValueAtPercentile(percentile float64) float64 {
	if h.totalCount == 0 {
		return 0
	}
	requested := hdrNextAfterDown(percentile)
	if requested < 0 {
		requested = 0
	}
	if requested > 100 {
		requested = 100
	}
	countAt := int64(math.Ceil(requested * float64(h.totalCount) / 100.0))
	if countAt < 1 {
		countAt = 1
	}
	var cum int64
	for _, idx := range h.sortedIndices() {
		cum += h.counts[idx]
		if cum >= countAt {
			va := h.valueFromIndex(idx)
			var res int64
			if percentile == 0 {
				res = h.lowestEquivalentValue(va)
			} else {
				res = h.highestEquivalentValue(va)
			}
			return float64(res) * h.ratio
		}
	}
	return 0
}

// PercentileAtOrBelowValue returns the percentage [0, 100] of values <= value.
func (h *HdrHistogram) PercentileAtOrBelowValue(value float64) float64 {
	if h.totalCount == 0 {
		return 100.0
	}
	if value < 0 {
		return 0
	}
	if !h.hasNonZero {
		// Only 0.0 values were recorded.
		return 100.0
	}
	var target int64
	if value >= h.high {
		target = h.countsArrayLength - 1
	} else {
		iv := int64(value * (1.0 / h.ratio))
		if iv < 0 {
			iv = 0
		}
		target = h.countsIndex(iv)
		if target > h.countsArrayLength-1 {
			target = h.countsArrayLength - 1
		}
	}
	var cum int64
	for idx, c := range h.counts {
		if idx <= target {
			cum += c
		}
	}
	return 100.0 * float64(cum) / float64(h.totalCount)
}

func hdrNextAfterDown(x float64) float64 {
	if x <= 0 {
		return x
	}
	return math.Float64frombits(math.Float64bits(x) - 1)
}
