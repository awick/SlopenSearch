package model

// l2SumF32Scalar sums complete groups of four. Keeping independent lanes and
// reducing them in pairs matches the SIMD path's floating-point operation order.
func l2SumF32Scalar(q, v []float32) float32 {
	var s0, s1, s2, s3 float32
	for i := 0; i < len(v); i += 4 {
		q0, v0 := q[i:i+4], v[i:i+4]
		d0 := q0[0] - v0[0]
		d1 := q0[1] - v0[1]
		d2 := q0[2] - v0[2]
		d3 := q0[3] - v0[3]
		s0 += d0 * d0
		s1 += d1 * d1
		s2 += d2 * d2
		s3 += d3 * d3
	}
	return (s0 + s1) + (s2 + s3)
}
