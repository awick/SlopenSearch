package aggs

import (
	"math"
	"sort"
)

// TDigest implements Ted Dunning's t-digest 3.x MergingDigest algorithm with
// the K_1 (arcsin) scale function, matching OpenSearch's TDigestState
// percentiles and percentile_ranks semantics in O(compression) memory.
type TDigest struct {
	compression float64
	maxCentroids int
	bufCap      int

	means   []float64
	weights []float64

	bufMeans   []float64
	bufWeights []float64

	totalWeight    float64
	unmergedWeight float64
	min            float64
	max            float64
	mergeCount     int
}

// NewTDigest creates a new MergingDigest with the given compression parameter
// (OpenSearch default is 100). Values below 10 are clamped to 10 internally.
func NewTDigest(compression float64) *TDigest {
	if math.IsNaN(compression) || compression < 10 {
		compression = 10
	}
	// Two-level compression: internal delta is 2*compression when merging
	// incrementally, giving tight centroid bounds <= ceil(compression)+10.
	maxC := int(math.Ceil(compression)) + 10
	bufCap := maxC * 5
	if bufCap < 100 {
		bufCap = 100
	}
	return &TDigest{
		compression:  compression,
		maxCentroids: maxC,
		bufCap:       bufCap,
		means:        make([]float64, 0, maxC),
		weights:      make([]float64, 0, maxC),
		bufMeans:     make([]float64, 0, bufCap),
		bufWeights:   make([]float64, 0, bufCap),
		min:          math.Inf(1),
		max:          math.Inf(-1),
	}
}

// Add inserts a single observation with weight 1.
func (d *TDigest) Add(x float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	d.AddWeighted(x, 1)
}

// AddWeighted inserts an observation with the given positive weight.
func (d *TDigest) AddWeighted(x, w float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.IsNaN(w) || w <= 0 {
		return
	}
	if x < d.min {
		d.min = x
	}
	if x > d.max {
		d.max = x
	}
	d.bufMeans = append(d.bufMeans, x)
	d.bufWeights = append(d.bufWeights, w)
	d.unmergedWeight += w
	if len(d.bufMeans) >= d.bufCap {
		d.Compress()
	}
}

// Count returns the total weight added to the digest.
func (d *TDigest) Count() float64 {
	return d.totalWeight + d.unmergedWeight
}

// CentroidCount returns the number of merged centroids (after compressing).
func (d *TDigest) CentroidCount() int {
	d.Compress()
	return len(d.means)
}

type tdPoint struct {
	mean   float64
	weight float64
}

// k1 implements ScaleFunction.K_1: k(q, delta) = (delta / (2*pi)) * asin(2*q - 1).
func tdK1(q, delta float64) float64 {
	if q <= 0 {
		return -delta / 4
	}
	if q >= 1 {
		return delta / 4
	}
	return (delta / (2 * math.Pi)) * math.Asin(2*q-1)
}

// k1Inv implements the inverse of K_1: q(k, delta) = (sin(2*pi*k/delta) + 1) / 2.
func tdK1Inv(k, delta float64) float64 {
	if k <= -delta/4 {
		return 0
	}
	if k >= delta/4 {
		return 1
	}
	return (math.Sin(2*math.Pi*k/delta) + 1) / 2
}

// Compress merges any buffered observations into the sorted centroid list.
func (d *TDigest) Compress() {
	if len(d.bufMeans) == 0 {
		return
	}
	total := len(d.means) + len(d.bufMeans)
	pts := make([]tdPoint, 0, total)
	for i := range d.means {
		pts = append(pts, tdPoint{mean: d.means[i], weight: d.weights[i]})
	}
	for i := range d.bufMeans {
		pts = append(pts, tdPoint{mean: d.bufMeans[i], weight: d.bufWeights[i]})
	}
	d.bufMeans = d.bufMeans[:0]
	d.bufWeights = d.bufWeights[:0]

	sort.Slice(pts, func(i, j int) bool {
		return pts[i].mean < pts[j].mean
	})

	d.totalWeight += d.unmergedWeight
	d.unmergedWeight = 0
	if d.totalWeight == 0 || len(pts) == 0 {
		d.means = d.means[:0]
		d.weights = d.weights[:0]
		return
	}

	// Alternate merge direction to eliminate directional bias (MergingDigest 3.x).
	reverse := (d.mergeCount % 2) == 1
	d.mergeCount++
	if reverse {
		for i, j := 0, len(pts)-1; i < j; i, j = i+1, j-1 {
			pts[i], pts[j] = pts[j], pts[i]
		}
	}

	d.means = d.means[:0]
	d.weights = d.weights[:0]

	wSoFar := 0.0
	kLimit := tdK1(0, d.compression) + 1
	qLimit := tdK1Inv(kLimit, d.compression)

	curMean := pts[0].mean
	curWeight := pts[0].weight

	for i := 1; i < len(pts); i++ {
		proposed := curWeight + pts[i].weight
		qNext := (wSoFar + proposed) / d.totalWeight
		if qNext <= qLimit {
			curMean += (pts[i].mean - curMean) * pts[i].weight / proposed
			curWeight = proposed
		} else {
			d.means = append(d.means, curMean)
			d.weights = append(d.weights, curWeight)
			wSoFar += curWeight
			kLimit = tdK1(wSoFar/d.totalWeight, d.compression) + 1
			qLimit = tdK1Inv(kLimit, d.compression)
			curMean = pts[i].mean
			curWeight = pts[i].weight
		}
	}
	d.means = append(d.means, curMean)
	d.weights = append(d.weights, curWeight)

	if reverse {
		for i, j := 0, len(d.means)-1; i < j; i, j = i+1, j-1 {
			d.means[i], d.means[j] = d.means[j], d.means[i]
			d.weights[i], d.weights[j] = d.weights[j], d.weights[i]
		}
	}
}

// Quantile estimates the value at quantile q in [0, 1], following MergingDigest.quantile.
func (d *TDigest) Quantile(q float64) float64 {
	d.Compress()
	n := len(d.means)
	if n == 0 || d.totalWeight == 0 {
		return math.NaN()
	}
	if n == 1 {
		return d.means[0]
	}
	if q < 0 {
		q = 0
	}
	if q > 1 {
		q = 1
	}

	index := q * d.totalWeight
	if index < 1 {
		return d.min
	}
	if index >= d.totalWeight-1 {
		return d.max
	}

	firstHalf := d.weights[0] / 2
	if index < firstHalf {
		if d.weights[0] > 1 {
			return d.min + (index-1)/(firstHalf-1)*(d.means[0]-d.min)
		}
		return d.means[0]
	}

	lastHalf := d.weights[n-1] / 2
	if d.totalWeight-index <= lastHalf {
		if d.weights[n-1] > 1 {
			return d.max - (d.totalWeight-index-1)/(lastHalf-1)*(d.max-d.means[n-1])
		}
		return d.means[n-1]
	}

	weightSoFar := firstHalf
	for i := 0; i < n-1; i++ {
		dw := (d.weights[i] + d.weights[i+1]) / 2
		if weightSoFar+dw > index {
			leftUnit := 0.0
			if d.weights[i] == 1 {
				if index-weightSoFar < 0.5 {
					return d.means[i]
				}
				leftUnit = 0.5
			}
			rightUnit := 0.0
			if d.weights[i+1] == 1 {
				if weightSoFar+dw-index <= 0.5 {
					return d.means[i+1]
				}
				rightUnit = 0.5
			}
			z1 := index - weightSoFar - leftUnit
			z2 := weightSoFar + dw - index - rightUnit
			return weightedAvg(d.means[i], z2, d.means[i+1], z1)
		}
		weightSoFar += dw
	}

	z1 := index - d.totalWeight - lastHalf
	z2 := lastHalf - z1
	return weightedAvg(d.means[n-1], z1, d.max, z2)
}

// CDF estimates the cumulative distribution function P(X <= x) in [0, 1],
// following MergingDigest.cdf.
func (d *TDigest) CDF(x float64) float64 {
	d.Compress()
	n := len(d.means)
	if n == 0 || d.totalWeight == 0 {
		return math.NaN()
	}
	if n == 1 {
		if x < d.min {
			return 0
		}
		if x > d.max {
			return 1
		}
		if d.max-d.min < 1e-12 {
			return 0.5
		}
		return (x - d.min) / (d.max - d.min)
	}
	if x < d.min {
		return 0
	}
	if x > d.max {
		return 1
	}

	if x == d.min {
		w := 0.0
		for i := 0; i < n && d.means[i] == x; i++ {
			w += d.weights[i]
		}
		if w > 0 {
			return w / 2 / d.totalWeight
		}
		return 0
	}
	if x == d.max {
		w := 0.0
		for i := n - 1; i >= 0 && d.means[i] == x; i-- {
			w += d.weights[i]
		}
		if w > 0 {
			return (d.totalWeight - w/2) / d.totalWeight
		}
		return 1
	}

	if x < d.means[0] {
		if d.weights[0] > 1 && d.means[0] > d.min {
			return (1 + (x-d.min)/(d.means[0]-d.min)*(d.weights[0]/2-1)) / d.totalWeight
		}
		return 0
	}
	if x > d.means[n-1] {
		if d.weights[n-1] > 1 && d.max > d.means[n-1] {
			return (d.totalWeight - 1 - (d.max-x)/(d.max-d.means[n-1])*(d.weights[n-1]/2-1)) / d.totalWeight
		}
		return 1
	}

	weightSoFar := 0.0
	for i := 0; i < n; i++ {
		if d.means[i] == x {
			eqW := d.weights[i]
			j := i + 1
			for j < n && d.means[j] == x {
				eqW += d.weights[j]
				j++
			}
			return (weightSoFar + eqW/2) / d.totalWeight
		}
		if i < n-1 && x > d.means[i] && x < d.means[i+1] {
			leftUnit := 0.0
			if d.weights[i] == 1 {
				leftUnit = 0.5
			}
			rightUnit := 0.0
			if d.weights[i+1] == 1 {
				rightUnit = 0.5
			}
			dw := (d.weights[i] + d.weights[i+1]) / 2
			if dw <= leftUnit+rightUnit {
				return (weightSoFar + d.weights[i]) / d.totalWeight
			}
			frac := (x - d.means[i]) / (d.means[i+1] - d.means[i])
			return (weightSoFar + d.weights[i]/2 + leftUnit + frac*(dw-leftUnit-rightUnit)) / d.totalWeight
		}
		weightSoFar += d.weights[i]
	}
	return 1
}
