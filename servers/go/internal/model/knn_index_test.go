package model

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func TestL2DistanceMatchesScalar(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	q, v := make([]float32, 259), make([]float32, 260)
	for i := range q {
		q[i] = float32(rng.NormFloat64())
		v[i] = float32(rng.NormFloat64())
	}
	for dim := 0; dim <= 256; dim++ {
		query, vector := q[1:1+dim], v[2:2+dim]
		blocks := dim &^ 3
		wantDist := float64(l2SumF32Scalar(query[:blocks], vector[:blocks]))
		for i := blocks; i < dim; i++ {
			d := query[i] - vector[i]
			wantDist += float64(d * d)
		}
		wantScore := float64(float32(1 / (1 + wantDist)))
		dist, score := l2DistF32(query, vector)
		if dist != wantDist || score != wantScore {
			t.Fatalf("dim %d: distance %g and score %g, want %g and %g", dim, dist, score, wantDist, wantScore)
		}
	}
}

func TestKnnVectorIndexSmallExactAndHNSWRecall(t *testing.T) {
	// Small corpus (exact flat float32 scan).
	small := NewIndex("small_vec")
	small.DocValues = map[string]DocFieldValues{}
	vecs := [][]any{
		{0.0, 0.0, 0.0},
		{1.0, 0.0, 0.0},
		{0.0, 2.0, 0.0},
		{5.0, 5.0, 5.0},
	}
	for i, v := range vecs {
		id := fmt.Sprintf("d%d", i)
		small.Order = append(small.Order, id)
		small.Docs[id] = map[string]any{"v": v}
		small.DocValues[id] = DocFieldValuesFromMap(map[string][]any{"v": v})
	}
	vi := small.KnnVectorIndex("v", "l2", 16, 100)
	if vi.HasHNSW() {
		t.Fatalf("small index (%d docs) should use flat float32 scan, not HNSW", vi.Len())
	}
	hits := vi.SearchTopK([]float64{0.9, 0.0, 0.0}, 2, 0)
	if len(hits) != 2 || hits[0].DocID != "d1" || hits[1].DocID != "d0" {
		t.Fatalf("small top-2 = %+v, want [d1, d0]", hits)
	}
	// Tied scores keep the earlier document slot even when visited later.
	filtered := vi.SearchTopKFiltered([]float64{0.5, 0, 0}, 1, []int{1, 0})
	if len(filtered) != 1 || filtered[0].DocID != "d0" || filtered[0].Score != float64(float32(0.8)) {
		t.Fatalf("filtered top-1 = %+v, want d0 at score 0.8", filtered)
	}

	// Large corpus (> 256 vectors) builds HNSW graph and achieves high recall.
	large := NewIndex("large_vec")
	large.DocValues = map[string]DocFieldValues{}
	const n = 600
	const dim = 8
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("v%d", i)
		arr := make([]any, dim)
		for d := 0; d < dim; d++ {
			arr[d] = math.Sin(float64(i*dim+d)*0.37) * 10.0
		}
		large.Order = append(large.Order, id)
		large.Docs[id] = map[string]any{"v": arr}
		large.DocValues[id] = DocFieldValuesFromMap(map[string][]any{"v": arr})
	}
	lvi := large.KnnVectorIndex("v", "l2", 16, 100)
	// Below hnswBuildThreshold (50000), KnnVectorIndex uses exact flat f32 scan.
	if lvi.HasHNSW() {
		t.Fatalf("600-doc index should use exact flat f32 scan below threshold")
	}
	// Explicitly build HNSW graph to test HNSW recall.
	lvi.hnsw = buildHNSW(lvi, 16, 100)
	if !lvi.HasHNSW() {
		t.Fatalf("explicit HNSW build should attach HNSW graph")
	}
	q := []float64{1.0, -2.0, 3.0, -4.0, 0.5, 1.5, -0.5, 2.5}
	hnswHits := lvi.SearchTopK(q, 10, 100)
	exactHits := lvi.exactScanTopK(q, 0, 10)
	exactSet := make(map[string]bool, len(exactHits))
	for _, h := range exactHits {
		exactSet[h.DocID] = true
	}
	matched := 0
	for _, h := range hnswHits {
		if exactSet[h.DocID] {
			matched++
		}
	}
	if matched < 9 {
		t.Fatalf("HNSW recall@10 = %d/10, want >= 9/10", matched)
	}
}
