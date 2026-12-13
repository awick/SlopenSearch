package aggs

import (
	"math"
	"testing"
)

func TestTDigestSmallExact(t *testing.T) {
	td := NewTDigest(100)
	for _, v := range []float64{10, 20, 30, 40, 50} {
		td.Add(v)
	}
	wantQ := map[float64]float64{
		0.01: 10,
		0.05: 10,
		0.25: 20,
		0.50: 30,
		0.75: 40,
		0.95: 50,
		0.99: 50,
	}
	for q, want := range wantQ {
		if got := td.Quantile(q); got != want {
			t.Errorf("Quantile(%v) = %v, want %v", q, got, want)
		}
	}
	wantCDF := map[float64]float64{
		5:  0,
		10: 0.1,
		25: 0.4,
		50: 0.9,
		60: 1.0,
	}
	for x, want := range wantCDF {
		if got := td.CDF(x); math.Abs(got-want) > 1e-9 {
			t.Errorf("CDF(%v) = %v, want %v", x, got, want)
		}
	}
}

func TestTDigestLargeScaleBounded(t *testing.T) {
	td := NewTDigest(100)
	for i := 1; i <= 2000; i++ {
		td.Add(float64(i))
	}
	if c := td.CentroidCount(); c > 120 {
		t.Fatalf("CentroidCount = %d, want <= 120 for compression=100", c)
	}
	// Reference OpenSearch 3.9 values for 1..2000:
	// p1=20.5, p50=1000.5, p99=1980.5; CDF(10)=0.475%, CDF(1000)=49.975%, CDF(1990)=99.475%
	if got := td.Quantile(0.01); math.Abs(got-20.5) > 1.0 {
		t.Errorf("p1 = %v, want ~20.5", got)
	}
	if got := td.Quantile(0.50); math.Abs(got-1000.5) > 2.0 {
		t.Errorf("p50 = %v, want ~1000.5", got)
	}
	if got := td.Quantile(0.99); math.Abs(got-1980.5) > 1.0 {
		t.Errorf("p99 = %v, want ~1980.5", got)
	}
	if got := td.CDF(1000) * 100; math.Abs(got-49.975) > 0.25 {
		t.Errorf("CDF(1000)*100 = %v, want ~49.975", got)
	}
	if got := td.CDF(1990) * 100; math.Abs(got-99.475) > 0.1 {
		t.Errorf("CDF(1990)*100 = %v, want ~99.475", got)
	}
}

func TestHdrHistogramOpenSearchParity(t *testing.T) {
	h := NewHdrHistogram(3)
	for _, v := range []float64{10, 20, 30, 40, 50} {
		h.RecordValue(v)
	}
	want := map[float64]float64{
		1:  10.0,
		25: 20.0078125,
		50: 30.0078125,
		75: 40.0234375,
		99: 50.0234375,
	}
	for p, w := range want {
		if got := h.ValueAtPercentile(p); got != w {
			t.Errorf("HDR3 p%v = %v, want %v", p, got, w)
		}
	}
	if got := h.PercentileAtOrBelowValue(10); got != 20.0 {
		t.Errorf("HDR3 rank(10) = %v, want 20.0", got)
	}
	if got := h.PercentileAtOrBelowValue(25); got != 40.0 {
		t.Errorf("HDR3 rank(25) = %v, want 40.0", got)
	}
	if got := h.PercentileAtOrBelowValue(50); got != 100.0 {
		t.Errorf("HDR3 rank(50) = %v, want 100.0", got)
	}
}

func TestHdrHistogramLargeAndZeroAndDescending(t *testing.T) {
	// Ascending 1..2000 matches OpenSearch 3.9 bit-for-bit.
	h3 := NewHdrHistogram(3)
	for i := 1; i <= 2000; i++ {
		h3.RecordValue(float64(i))
	}
	if got := h3.ValueAtPercentile(1); got != 20.0146484375 {
		t.Errorf("HDR3 1..2000 p1 = %v, want 20.0146484375", got)
	}
	if got := h3.ValueAtPercentile(50); got != 1000.4990234375 {
		t.Errorf("HDR3 1..2000 p50 = %v, want 1000.4990234375", got)
	}
	if got := h3.ValueAtPercentile(99); got != 1980.9990234375 {
		t.Errorf("HDR3 1..2000 p99 = %v, want 1980.9990234375", got)
	}

	// Descending insertion (forces low shift down + bucket remap) + 0.0 values.
	hd := NewHdrHistogram(3)
	hd.RecordValue(0)
	for i := 500; i >= 1; i-- {
		hd.RecordValue(float64(i))
	}
	hd.RecordValue(0)
	if got := hd.ValueAtPercentile(0); got != 0 {
		t.Errorf("HDR desc p0 = %v, want 0", got)
	}
	if got := hd.ValueAtPercentile(50); math.Abs(got-250) > 1.0 {
		t.Errorf("HDR desc p50 = %v, want ~250", got)
	}
}
