//go:build !amd64 || purego

package model

func l2SumF32(q, v []float32) float32 {
	return l2SumF32Scalar(q, v)
}
