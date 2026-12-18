package model

import (
	"container/heap"
	"math"
	"math/bits"
	"runtime"
	"sort"
	"sync"

	"slopensearch/internal/jsonv"
)

const hnswBuildThreshold = 50000

// KnnHit is a single scored k-NN search result.
type KnnHit struct {
	DocID string
	Slot  int
	Dist  float64
	Score float64
}

// KnnVectorIndex stores vectors for one knn_vector field in a compact
// contiguous []float32 slab (4 bytes/dim) with an optional HNSW graph built
// automatically once the corpus exceeds hnswBuildThreshold vectors.
type KnnVectorIndex struct {
	Field    string
	Space    string
	Dim      int
	Data     []float32 // flat len(DocIDs) * Dim
	NormSq   []float64 // precomputed squared L2 norm per slot (used for cosinesimil)
	DocIDs   []string  // in Index.Order order
	IDToSlot map[string]int

	hnsw *hnswGraph
}

type knnCacheKey struct {
	field string
	space string
	m     int
	efC   int
}

type knnIndexCache struct {
	mu         sync.RWMutex
	dvGen      uint64
	refreshGen uint64
	pendingLen int
	entries    map[knnCacheKey]*KnnVectorIndex
}

// KnnVectorIndex returns (and lazily builds/caches) the compact float32 + HNSW
// vector index for (field, space). Automatically rebuilt when documents or
// refresh visibility change.
func (idx *Index) KnnVectorIndex(field, space string, m, efConstruction int) *KnnVectorIndex {
	if m <= 0 {
		m = 16
	}
	if efConstruction <= 0 {
		efConstruction = 100
	}
	key := knnCacheKey{field: field, space: space, m: m, efC: efConstruction}
	dvGen := idx.DVGen
	rGen := idx.refreshGen
	pLen := len(idx.Pending)

	idx.knnIndex.mu.RLock()
	if idx.knnIndex.entries != nil &&
		idx.knnIndex.dvGen == dvGen &&
		idx.knnIndex.refreshGen == rGen &&
		idx.knnIndex.pendingLen == pLen {
		if vi, ok := idx.knnIndex.entries[key]; ok {
			idx.knnIndex.mu.RUnlock()
			return vi
		}
	}
	idx.knnIndex.mu.RUnlock()

	vi := buildKnnVectorIndex(idx, field, space, m, efConstruction)

	idx.knnIndex.mu.Lock()
	if idx.knnIndex.entries == nil ||
		idx.knnIndex.dvGen != dvGen ||
		idx.knnIndex.refreshGen != rGen ||
		idx.knnIndex.pendingLen != pLen {
		idx.knnIndex.entries = make(map[knnCacheKey]*KnnVectorIndex)
		idx.knnIndex.dvGen = dvGen
		idx.knnIndex.refreshGen = rGen
		idx.knnIndex.pendingLen = pLen
	}
	idx.knnIndex.entries[key] = vi
	idx.knnIndex.mu.Unlock()
	return vi
}

func buildKnnVectorIndex(idx *Index, field, space string, m, efConstruction int) *KnnVectorIndex {
	vi := &KnnVectorIndex{
		Field:    field,
		Space:    space,
		IDToSlot: make(map[string]int),
	}
	var scratch []float32
	for _, id := range idx.Order {
		if _, ok := idx.Docs[id]; !ok {
			continue
		}
		if _, pending := idx.Pending[id]; pending {
			continue
		}
		dv := idx.DocValues[id]
		if dv.IsNil() {
			continue
		}
		var buf [1]any
		vals, _ := dv.GetInto(field, &buf)
		if len(vals) == 0 {
			continue
		}
		if len(vals) == 1 {
			if f32s, ok := vals[0].([]float32); ok {
				if len(f32s) == 0 {
					continue
				}
				if vi.Dim == 0 {
					vi.Dim = len(f32s)
					vi.Data = make([]float32, 0, len(idx.Order)*vi.Dim)
					vi.DocIDs = make([]string, 0, len(idx.Order))
					if space == "cosinesimil" {
						vi.NormSq = make([]float64, 0, len(idx.Order))
					}
				}
				if len(f32s) != vi.Dim {
					continue
				}
				slot := len(vi.DocIDs)
				vi.IDToSlot[id] = slot
				vi.DocIDs = append(vi.DocIDs, id)
				vi.Data = append(vi.Data, f32s...)
				if space == "cosinesimil" {
					var normSq float64
					for _, x := range f32s {
						d := float64(x)
						normSq += d * d
					}
					vi.NormSq = append(vi.NormSq, normSq)
				}
				continue
			}
			if arr, ok := vals[0].([]any); ok {
				vals = arr
			}
		}
		if len(vals) == 0 {
			continue
		}
		if vi.Dim == 0 {
			vi.Dim = len(vals)
			vi.Data = make([]float32, 0, len(idx.Order)*vi.Dim)
			vi.DocIDs = make([]string, 0, len(idx.Order))
			if space == "cosinesimil" {
				vi.NormSq = make([]float64, 0, len(idx.Order))
			}
		}
		if len(vals) != vi.Dim {
			continue
		}
		scratch = scratch[:0]
		valid := true
		var normSq float64
		for _, e := range vals {
			f, ok := jsonv.ToFloat(e)
			if !ok {
				valid = false
				break
			}
			f32 := float32(f)
			scratch = append(scratch, f32)
			if space == "cosinesimil" {
				d := float64(f32)
				normSq += d * d
			}
		}
		if !valid {
			continue
		}
		slot := len(vi.DocIDs)
		vi.IDToSlot[id] = slot
		vi.DocIDs = append(vi.DocIDs, id)
		vi.Data = append(vi.Data, scratch...)
		if space == "cosinesimil" {
			vi.NormSq = append(vi.NormSq, normSq)
		}
	}
	if len(vi.DocIDs) > hnswBuildThreshold && vi.Dim > 0 {
		vi.hnsw = buildHNSW(vi, m, efConstruction)
	}
	return vi
}

// Len returns the number of indexed vectors.
func (vi *KnnVectorIndex) Len() int { return len(vi.DocIDs) }

// HasHNSW reports whether the HNSW graph is built for this vector index.
func (vi *KnnVectorIndex) HasHNSW() bool { return vi.hnsw != nil }

// VectorAt returns the float32 slice for slot.
func (vi *KnnVectorIndex) VectorAt(slot int) []float32 {
	off := slot * vi.Dim
	return vi.Data[off : off+vi.Dim]
}

// DistanceAndScore computes (rawDistance, opensearchScore) between a float64
// query vector and the compact float32 vector at slot. qNormSq is the squared
// L2 norm of q (only used for cosinesimil).
func (vi *KnnVectorIndex) DistanceAndScore(q []float64, qNormSq float64, slot int) (float64, float64) {
	v := vi.VectorAt(slot)
	switch vi.Space {
	case "cosinesimil":
		var dot float64
		for i, fv := range v {
			dot += q[i] * float64(fv)
		}
		cos := 0.0
		nbSq := vi.NormSq[slot]
		if qNormSq > 0 && nbSq > 0 {
			cos = dot / math.Sqrt(qNormSq*nbSq)
		}
		return 1 - cos, float64(float32((1 + cos) / 2))
	case "innerproduct":
		var ip float64
		for i, fv := range v {
			ip += q[i] * float64(fv)
		}
		if ip >= 0 {
			return -ip, float64(float32(1 + ip))
		}
		return -ip, float64(float32(1 / (1 - ip)))
	case "hamming":
		bitsCount := 0
		for i, fv := range v {
			x := uint8(int8(q[i])) ^ uint8(int8(fv))
			bitsCount += bits.OnesCount8(x)
		}
		d := float64(bitsCount)
		return d, float64(float32(1 / (1 + d)))
	case "l1":
		var s float64
		for i, fv := range v {
			s += math.Abs(q[i] - float64(fv))
		}
		return s, float64(float32(1 / (1 + s)))
	case "linf":
		var s float64
		for i, fv := range v {
			diff := math.Abs(q[i] - float64(fv))
			if diff > s {
				s = diff
			}
		}
		return s, float64(float32(1 / (1 + s)))
	default: // l2 (4x-unrolled float32-friendly loop)
		var s0, s1, s2, s3 float64
		n := len(v)
		i := 0
		for ; i+3 < n; i += 4 {
			d0 := q[i] - float64(v[i])
			d1 := q[i+1] - float64(v[i+1])
			d2 := q[i+2] - float64(v[i+2])
			d3 := q[i+3] - float64(v[i+3])
			s0 += d0 * d0
			s1 += d1 * d1
			s2 += d2 * d2
			s3 += d3 * d3
		}
		s := (s0 + s1) + (s2 + s3)
		for ; i < n; i++ {
			diff := q[i] - float64(v[i])
			s += diff * diff
		}
		return s, float64(float32(1 / (1 + s)))
	}
}

func (vi *KnnVectorIndex) distSlots(a, b int) float64 {
	va := vi.VectorAt(a)
	vb := vi.VectorAt(b)
	switch vi.Space {
	case "cosinesimil":
		var dot float64
		for i := range va {
			dot += float64(va[i]) * float64(vb[i])
		}
		naSq, nbSq := vi.NormSq[a], vi.NormSq[b]
		if naSq > 0 && nbSq > 0 {
			return 1 - dot/math.Sqrt(naSq*nbSq)
		}
		return 1
	case "innerproduct":
		var ip float64
		for i := range va {
			ip += float64(va[i]) * float64(vb[i])
		}
		return -ip
	case "hamming":
		bitsCount := 0
		for i := range va {
			bitsCount += bits.OnesCount8(uint8(int8(va[i])) ^ uint8(int8(vb[i])))
		}
		return float64(bitsCount)
	case "l1":
		var s float64
		for i := range va {
			s += math.Abs(float64(va[i]) - float64(vb[i]))
		}
		return s
	case "linf":
		var s float64
		for i := range va {
			diff := math.Abs(float64(va[i]) - float64(vb[i]))
			if diff > s {
				s = diff
			}
		}
		return s
	default:
		var s float64
		for i := range va {
			diff := float64(va[i]) - float64(vb[i])
			s += diff * diff
		}
		return s
	}
}

func queryNormSq(space string, q []float64) float64 {
	if space != "cosinesimil" {
		return 0
	}
	var s float64
	for _, x := range q {
		s += x * x
	}
	return s
}

// SearchTopK returns the top k nearest vectors (highest OpenSearch score,
// breaking ties by earliest Index.Order slot). Uses HNSW when built and
// beneficial, otherwise performs a fast flat float32 scan.
func (vi *KnnVectorIndex) SearchTopK(q []float64, k, efSearch int) []KnnHit {
	n := len(vi.DocIDs)
	if n == 0 || k <= 0 || len(q) != vi.Dim {
		return nil
	}
	qn := queryNormSq(vi.Space, q)
	if vi.hnsw != nil && k < n/2 {
		if efSearch < k {
			efSearch = k
		}
		if efSearch < 256 {
			efSearch = 256
		}
		return vi.hnsw.search(vi, q, qn, k, efSearch)
	}
	return vi.exactScanTopK(q, qn, k)
}

// SearchTopKFiltered returns the top k nearest vectors among the given slots.
func (vi *KnnVectorIndex) SearchTopKFiltered(q []float64, k int, slots []int) []KnnHit {
	return vi.SearchTopKCandidates(q, min(k, len(slots)), func(visit func(int)) {
		for _, slot := range slots {
			visit(slot)
		}
	})
}

// SearchTopKCandidates ranks each slot as the candidate traversal supplies it.
func (vi *KnnVectorIndex) SearchTopKCandidates(q []float64, k int, candidates func(visit func(int))) []KnnHit {
	if len(vi.DocIDs) == 0 || k <= 0 || len(q) != vi.Dim {
		return nil
	}
	qn := queryNormSq(vi.Space, q)
	var h worstScoreHeap
	var qf32 []float32
	isL2 := vi.Space == "" || vi.Space == "l2"
	dim := vi.Dim
	data := vi.Data
	candidates(func(slot int) {
		if h == nil {
			h = make(worstScoreHeap, 0, min(k, 64))
			if isL2 {
				qf32 = make([]float32, len(q))
				for i, x := range q {
					qf32[i] = float32(x)
				}
			}
		}
		var d, s float64
		if isL2 {
			d, s = l2DistF32(qf32, data[slot*dim:(slot+1)*dim])
		} else {
			d, s = vi.DistanceAndScore(q, qn, slot)
		}
		if len(h) < k {
			heap.Push(&h, KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: s})
		} else if s > h[0].Score || (s == h[0].Score && slot < h[0].Slot) {
			h[0] = KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: s}
			heap.Fix(&h, 0)
		}
	})
	if len(h) == 0 {
		return nil
	}
	sort.Slice(h, func(i, j int) bool {
		if h[i].Score != h[j].Score {
			return h[i].Score > h[j].Score
		}
		return h[i].Slot < h[j].Slot
	})
	return h
}

func l2DistF32(q, v []float32) (float64, float64) {
	blocks := len(v) &^ 3
	var s float64
	if blocks >= 16 {
		s = float64(l2SumF32(q[:blocks], v[:blocks]))
	} else if blocks > 0 {
		s = float64(l2SumF32Scalar(q[:blocks], v[:blocks]))
	}
	for i := blocks; i < len(v); i++ {
		d := q[i] - v[i]
		s += float64(d * d)
	}
	return s, float64(float32(1 / (1 + s)))
}

func (vi *KnnVectorIndex) exactScanTopK(q []float64, qn float64, k int) []KnnHit {
	n := len(vi.DocIDs)
	if k > n {
		k = n
	}
	qf32 := make([]float32, len(q))
	for i, x := range q {
		qf32[i] = float32(x)
	}
	isL2 := vi.Space == "" || vi.Space == "l2"
	dim := vi.Dim
	data := vi.Data
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if n < 2048 || workers <= 1 {
		h := make(worstScoreHeap, 0, k+1)
		for slot := 0; slot < n; slot++ {
			var d, s float64
			if isL2 {
				d, s = l2DistF32(qf32, data[slot*dim:(slot+1)*dim])
			} else {
				d, s = vi.DistanceAndScore(q, qn, slot)
			}
			if len(h) < k {
				heap.Push(&h, KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: s})
			} else if s > h[0].Score || (s == h[0].Score && slot < h[0].Slot) {
				h[0] = KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: s}
				heap.Fix(&h, 0)
			}
		}
		sort.Slice(h, func(i, j int) bool {
			if h[i].Score != h[j].Score {
				return h[i].Score > h[j].Score
			}
			return h[i].Slot < h[j].Slot
		})
		return h
	}
	parts := make([]worstScoreHeap, workers)
	chunk := (n + workers - 1) / workers
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		start := w * chunk
		if start >= n {
			break
		}
		end := start + chunk
		if end > n {
			end = n
		}
		wg.Add(1)
		go func(wi, s0, e0 int) {
			defer wg.Done()
			h := make(worstScoreHeap, 0, k+1)
			for slot := s0; slot < e0; slot++ {
				var d, sc float64
				if isL2 {
					d, sc = l2DistF32(qf32, data[slot*dim:(slot+1)*dim])
				} else {
					d, sc = vi.DistanceAndScore(q, qn, slot)
				}
				if len(h) < k {
					heap.Push(&h, KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: sc})
				} else if sc > h[0].Score || (sc == h[0].Score && slot < h[0].Slot) {
					h[0] = KnnHit{DocID: vi.DocIDs[slot], Slot: slot, Dist: d, Score: sc}
					heap.Fix(&h, 0)
				}
			}
			parts[wi] = h
		}(w, start, end)
	}
	wg.Wait()
	merged := make([]KnnHit, 0, k*workers)
	for _, p := range parts {
		merged = append(merged, p...)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].Score != merged[j].Score {
			return merged[i].Score > merged[j].Score
		}
		return merged[i].Slot < merged[j].Slot
	})
	if len(merged) > k {
		merged = merged[:k]
	}
	return merged
}

// worstScoreHeap keeps the worst (lowest score, or highest slot on tie) at index 0.
type worstScoreHeap []KnnHit

func (h worstScoreHeap) Len() int { return len(h) }
func (h worstScoreHeap) Less(i, j int) bool {
	if h[i].Score != h[j].Score {
		return h[i].Score < h[j].Score
	}
	return h[i].Slot > h[j].Slot
}
func (h worstScoreHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *worstScoreHeap) Push(x any)   { *h = append(*h, x.(KnnHit)) }
func (h *worstScoreHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// ---------------------------------------------------------------- HNSW graph

type hnswGraph struct {
	m        int
	mMax0    int
	efC      int
	ml       float64
	entry    int
	maxLevel int
	// levels[node][layer] = neighbor node slots
	levels [][][]uint32
}

type hnswCand struct {
	slot int
	dist float64
}

type minDistHeap []hnswCand

func (h minDistHeap) Len() int           { return len(h) }
func (h minDistHeap) Less(i, j int) bool { return h[i].dist < h[j].dist }
func (h minDistHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minDistHeap) Push(x any)        { *h = append(*h, x.(hnswCand)) }
func (h *minDistHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type maxDistHeap []hnswCand

func (h maxDistHeap) Len() int           { return len(h) }
func (h maxDistHeap) Less(i, j int) bool { return h[i].dist > h[j].dist }
func (h maxDistHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxDistHeap) Push(x any)        { *h = append(*h, x.(hnswCand)) }
func (h *maxDistHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func buildHNSW(vi *KnnVectorIndex, m, efC int) *hnswGraph {
	if m < 2 {
		m = 2
	}
	if efC < m {
		efC = m
	}
	n := len(vi.DocIDs)
	g := &hnswGraph{
		m:      m,
		mMax0:  m * 2,
		efC:    efC,
		ml:     1.0 / math.Log(float64(m)),
		levels: make([][][]uint32, n),
	}

	visited := make([]uint32, n)
	var visitTag uint32

	for node := 0; node < n; node++ {
		// Deterministic uniform (0, 1) from SplitMix64.
		u := float64(splitMix64(uint64(node)+1)>>11+1) / float64(uint64(1)<<53+1)
		lvl := int(math.Floor(-math.Log(u) * g.ml))
		if lvl > 16 {
			lvl = 16
		}
		g.levels[node] = make([][]uint32, lvl+1)
		if node == 0 {
			g.entry = 0
			g.maxLevel = lvl
			continue
		}

		ep := g.entry
		epDist := vi.distSlots(node, ep)
		// Greedy descent from maxLevel down to lvl+1.
		for lc := g.maxLevel; lc > lvl; lc-- {
			changed := true
			for changed {
				changed = false
				if lc < len(g.levels[ep]) {
					for _, nb := range g.levels[ep][lc] {
						d := vi.distSlots(node, int(nb))
						if d < epDist {
							epDist = d
							ep = int(nb)
							changed = true
						}
					}
				}
			}
		}

		topLayer := lvl
		if topLayer > g.maxLevel {
			topLayer = g.maxLevel
		}
		for lc := topLayer; lc >= 0; lc-- {
			visitTag++
			cands := g.searchLayerBySlot(vi, node, ep, g.efC, lc, visited, visitTag)
			if len(cands) > 0 {
				ep = cands[0].slot
			}
			mMax := g.m
			if lc == 0 {
				mMax = g.mMax0
			}
			limit := mMax
			if limit > len(cands) {
				limit = len(cands)
			}
			nbs := make([]uint32, 0, limit)
			for i := 0; i < limit; i++ {
				nbs = append(nbs, uint32(cands[i].slot))
			}
			g.levels[node][lc] = nbs

			for _, nbU := range nbs {
				nb := int(nbU)
				if lc >= len(g.levels[nb]) {
					continue
				}
				list := append(g.levels[nb][lc], uint32(node))
				if len(list) > mMax {
					// Shrink neighbor list keeping the mMax closest to nb.
					scored := make([]hnswCand, len(list))
					for i, x := range list {
						scored[i] = hnswCand{slot: int(x), dist: vi.distSlots(nb, int(x))}
					}
					sort.Slice(scored, func(i, j int) bool { return scored[i].dist < scored[j].dist })
					list = list[:mMax]
					for i := 0; i < mMax; i++ {
						list[i] = uint32(scored[i].slot)
					}
				}
				g.levels[nb][lc] = list
			}
		}

		if lvl > g.maxLevel {
			g.entry = node
			g.maxLevel = lvl
		}
	}
	return g
}

func (g *hnswGraph) searchLayerBySlot(vi *KnnVectorIndex, querySlot, ep, ef, layer int, visited []uint32, tag uint32) []hnswCand {
	d0 := vi.distSlots(querySlot, ep)
	visited[ep] = tag
	cands := &minDistHeap{{slot: ep, dist: d0}}
	results := &maxDistHeap{{slot: ep, dist: d0}}

	for cands.Len() > 0 {
		cur := heap.Pop(cands).(hnswCand)
		if cur.dist > (*results)[0].dist && results.Len() >= ef {
			break
		}
		if layer < len(g.levels[cur.slot]) {
			for _, nbU := range g.levels[cur.slot][layer] {
				nb := int(nbU)
				if visited[nb] == tag {
					continue
				}
				visited[nb] = tag
				d := vi.distSlots(querySlot, nb)
				if results.Len() < ef || d < (*results)[0].dist {
					heap.Push(cands, hnswCand{slot: nb, dist: d})
					heap.Push(results, hnswCand{slot: nb, dist: d})
					if results.Len() > ef {
						heap.Pop(results)
					}
				}
			}
		}
	}
	out := []hnswCand(*results)
	sort.Slice(out, func(i, j int) bool { return out[i].dist < out[j].dist })
	return out
}

func (g *hnswGraph) search(vi *KnnVectorIndex, q []float64, qn float64, k, ef int) []KnnHit {
	ep := g.entry
	epDist, _ := vi.DistanceAndScore(q, qn, ep)
	for lc := g.maxLevel; lc > 0; lc-- {
		changed := true
		for changed {
			changed = false
			if lc < len(g.levels[ep]) {
				for _, nb := range g.levels[ep][lc] {
					d, _ := vi.DistanceAndScore(q, qn, int(nb))
					if d < epDist {
						epDist = d
						ep = int(nb)
						changed = true
					}
				}
			}
		}
	}

	n := len(vi.DocIDs)
	visited := make([]uint64, (n+63)/64)
	setVisited := func(s int) bool {
		w := s >> 6
		b := uint64(1) << (uint(s) & 63)
		if visited[w]&b != 0 {
			return false
		}
		visited[w] |= b
		return true
	}

	setVisited(ep)
	cands := &minDistHeap{{slot: ep, dist: epDist}}
	results := &maxDistHeap{{slot: ep, dist: epDist}}

	for cands.Len() > 0 {
		cur := heap.Pop(cands).(hnswCand)
		if cur.dist > (*results)[0].dist && results.Len() >= ef {
			break
		}
		for _, nbU := range g.levels[cur.slot][0] {
			nb := int(nbU)
			if !setVisited(nb) {
				continue
			}
			d, _ := vi.DistanceAndScore(q, qn, nb)
			if results.Len() < ef || d < (*results)[0].dist {
				heap.Push(cands, hnswCand{slot: nb, dist: d})
				heap.Push(results, hnswCand{slot: nb, dist: d})
				if results.Len() > ef {
					heap.Pop(results)
				}
			}
		}
	}

	hits := make([]KnnHit, 0, results.Len())
	for _, c := range *results {
		d, s := vi.DistanceAndScore(q, qn, c.slot)
		hits = append(hits, KnnHit{DocID: vi.DocIDs[c.slot], Slot: c.slot, Dist: d, Score: s})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Slot < hits[j].Slot
	})
	if len(hits) > k {
		hits = hits[:k]
	}
	return hits
}
