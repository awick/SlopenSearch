//go:build !purego

package model

// l2SumF32 sums squared differences over equal-length slices whose lengths are
// multiples of four. The caller sums any remaining components separately.
//
//go:noescape
func l2SumF32(q, v []float32) float32
