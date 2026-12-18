package aggs

import (
	"encoding/binary"
	"hash/maphash"
	"math"
	"math/bits"
)

// cardinalitySketch uses the OpenSearch sparse encoding and dense HLL++
// estimator. Sparse storage grows with the number of hashes only until 3/16
// of the register count, after which there is one byte per register.
type cardinalitySketch struct {
	precision   uint
	sparse      []uint32
	sparseSeed  maphash.Seed
	sparseCount int
	registers   []uint8
}

func newCardinalitySketch(threshold float64, specified bool) cardinalitySketch {
	precision := 14
	if specified {
		count := uint64(min(threshold, 1<<18))
		tableBytes := ((4*count + 2) / 3) * 4
		precision = min(18, max(4, bits.Len64(tableBytes)))
	}
	return cardinalitySketch{precision: uint(precision)}
}

func (s *cardinalitySketch) add(hash uint64) {
	if s.registers != nil {
		index := hash >> (64 - s.precision)
		rank := 1 + min(bits.LeadingZeros64(hash<<s.precision), int(64-s.precision))
		s.registers[index] = max(s.registers[index], uint8(rank))
		return
	}
	const sparsePrecision = 25
	extraBits := sparsePrecision - s.precision
	key := uint32(hash >> (64 - sparsePrecision))
	encoded := key << 1
	if key&((1<<extraBits)-1) == 0 {
		rank := 1 + min(bits.LeadingZeros64(hash<<sparsePrecision), 64-sparsePrecision)
		encoded = key<<7 | uint32(rank)<<1 | 1
	}
	// An all-zero key has an explicit rank, so zero is available as an empty slot.
	if s.sparse == nil {
		s.sparse = make([]uint32, 8)
		s.sparseSeed = maphash.MakeSeed()
	}
	slot := sparseCardinalitySlot(s.sparse, s.sparseSeed, encoded)
	if s.sparse[slot] != 0 {
		return
	}
	s.sparse[slot] = encoded
	s.sparseCount++
	registerCount := 1 << s.precision
	if s.sparseCount <= registerCount*3/16 {
		if s.sparseCount > len(s.sparse)*3/4 {
			s.growSparse()
		}
		return
	}
	s.registers = make([]uint8, registerCount)
	for _, entry := range s.sparse {
		if entry == 0 {
			continue
		}
		var key uint32
		var rank uint8
		if entry&1 == 1 {
			key = entry >> 7
			rank = uint8((entry>>1)&63) + uint8(extraBits)
		} else {
			key = entry >> 1
			rank = 1 + uint8(bits.LeadingZeros32(key<<(32-extraBits)))
		}
		index := key >> extraBits
		s.registers[index] = max(s.registers[index], rank)
	}
	s.sparse = nil
}

func sparseCardinalitySlot(table []uint32, seed maphash.Seed, encoded uint32) int {
	mask := len(table) - 1
	slot := int(maphash.Comparable(seed, encoded)) & mask
	for table[slot] != 0 && table[slot] != encoded {
		slot = (slot + 1) & mask
	}
	return slot
}

func (s *cardinalitySketch) growSparse() {
	next := make([]uint32, 2*len(s.sparse))
	for _, entry := range s.sparse {
		if entry != 0 {
			next[sparseCardinalitySlot(next, s.sparseSeed, entry)] = entry
		}
	}
	s.sparse = next
}

func (s *cardinalitySketch) count() int {
	if s.registers == nil {
		return linearCardinality(1<<25, (1<<25)-s.sparseCount)
	}
	var inverseSum float64
	zeros := 0
	for _, rank := range s.registers {
		inverseSum += 1 / float64(uint64(1)<<rank)
		if rank == 0 {
			zeros++
		}
	}
	m := float64(len(s.registers))
	alpha := 0.7213 / (1 + 1.079/m)
	switch s.precision {
	case 4:
		alpha = 0.673
	case 5:
		alpha = 0.697
	}
	estimate := alpha * m * m / inverseSum
	thresholds := [...]int{10, 20, 40, 80, 220, 400, 900, 1800, 3100, 6500, 11500, 20000, 50000, 120000, 350000}
	if zeros > 0 {
		linear := linearCardinality(len(s.registers), zeros)
		if linear <= thresholds[s.precision-4] {
			return linear
		}
	}
	if estimate <= 5*m {
		estimate -= hllBias(s.precision, estimate)
	}
	return int(math.Round(estimate))
}

func linearCardinality(total, empty int) int {
	return int(math.Round(float64(total) * math.Log(float64(total)/float64(empty))))
}

func hllBias(precision uint, estimate float64) float64 {
	raw, bias := hllRawEstimates[precision-4], hllBiases[precision-4]
	var weights [6]float64
	start := len(raw) - len(weights)
	for i, sample := range raw {
		diff := math.Abs(sample - estimate)
		if diff == 0 {
			return bias[i]
		}
		weight := 1 / diff
		slot := i % len(weights)
		if weights[slot] >= weight {
			start = i - len(weights)
			break
		}
		weights[slot] = weight
	}
	var sum, totalWeight float64
	for i, weight := range weights {
		sum += weight * bias[start+i]
		totalWeight += weight
	}
	return sum / totalWeight
}

// OpenSearch numeric collectors use HPPC BitMixer.mix64.
func cardinalityNumericHash(n uint64) uint64 {
	n = (n ^ (n >> 32)) * 0x4cd6944c5cc20b6d
	n = (n ^ (n >> 29)) * 0xfc12c5b19d3259e9
	return n ^ (n >> 32)
}

// OpenSearch keyword collectors use h1 of MurmurHash3 x64_128, seeded with zero.
func cardinalityStringHash(value string) uint64 {
	const c1 = 0x87c37b91114253d5
	const c2 = 0x4cf5ad432745937f
	length := uint64(len(value))
	var h1, h2 uint64
	for len(value) >= 16 {
		k1 := binary.LittleEndian.Uint64([]byte(value[:8]))
		k2 := binary.LittleEndian.Uint64([]byte(value[8:16]))
		h1 ^= bits.RotateLeft64(k1*c1, 31) * c2
		h1 = (bits.RotateLeft64(h1, 27)+h2)*5 + 0x52dce729
		h2 ^= bits.RotateLeft64(k2*c2, 33) * c1
		h2 = (bits.RotateLeft64(h2, 31)+h1)*5 + 0x38495ab5
		value = value[16:]
	}
	var k1, k2 uint64
	for i := 0; i < min(8, len(value)); i++ {
		k1 |= uint64(value[i]) << (8 * i)
	}
	for i := 8; i < len(value); i++ {
		k2 |= uint64(value[i]) << (8 * (i - 8))
	}
	h1 ^= bits.RotateLeft64(k1*c1, 31)*c2 ^ length
	h2 ^= bits.RotateLeft64(k2*c2, 33)*c1 ^ length
	h1 += h2
	h2 += h1
	return murmurFinal(h1) + murmurFinal(h2)
}

func murmurFinal(n uint64) uint64 {
	n = (n ^ n>>33) * 0xff51afd7ed558ccd
	n = (n ^ n>>33) * 0xc4ceb9fe1a85ec53
	return n ^ n>>33
}
