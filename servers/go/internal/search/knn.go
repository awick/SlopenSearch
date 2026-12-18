package search

import (
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"unsafe"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

func knnFieldDef(idx *model.Index, path string) (map[string]any, bool) {
	props, _ := idx.Mappings["properties"].(map[string]any)
	parts := strings.Split(path, ".")
	nested := false
	for i, p := range parts {
		def, ok := props[p].(map[string]any)
		if !ok {
			return nil, false
		}
		if i == len(parts)-1 {
			return def, nested
		}
		if t, _ := def["type"].(string); t == "nested" {
			nested = true
		}
		props, _ = def["properties"].(map[string]any)
	}
	return nil, false
}

// knnDistanceScore returns the raw distance-like value and the OpenSearch score.
func knnDistanceScore(space string, q, d []float64) (float64, float64) {
	switch space {
	case "cosinesimil":
		dot, na, nb := 0.0, 0.0, 0.0
		for i := range q {
			dot += q[i] * d[i]
			na += q[i] * q[i]
			nb += d[i] * d[i]
		}
		cos := 0.0
		if na > 0 && nb > 0 {
			cos = dot / math.Sqrt(na*nb)
		}
		return 1 - cos, float64(float32((1 + cos) / 2))
	case "innerproduct":
		ip := 0.0
		for i := range q {
			ip += q[i] * d[i]
		}
		if ip >= 0 {
			return -ip, float64(float32(1 + ip))
		}
		return -ip, float64(float32(1 / (1 - ip)))
	case "hamming":
		bits := 0
		for i := range q {
			x := uint8(int8(q[i])) ^ uint8(int8(d[i]))
			for x != 0 {
				bits += int(x & 1)
				x >>= 1
			}
		}
		return float64(bits), float64(float32(1 / (1 + float64(bits))))
	case "l1":
		s := 0.0
		for i := range q {
			s += math.Abs(q[i] - d[i])
		}
		return s, float64(float32(1 / (1 + s)))
	case "linf":
		s := 0.0
		for i := range q {
			s = math.Max(s, math.Abs(q[i]-d[i]))
		}
		return s, float64(float32(1 / (1 + s)))
	default:
		s := 0.0
		for i := range q {
			s += (q[i] - d[i]) * (q[i] - d[i])
		}
		return s, float64(float32(1 / (1 + s)))
	}
}

type knnPlanKey struct {
	index  *model.Index
	clause unsafe.Pointer
}

type knnPlanResult struct {
	scores map[string]float64
	boost  float64
}

type knnCacheEntry struct {
	body   map[string]any
	idx    *model.Index
	scores map[string]float64
}

var (
	knnCacheMu sync.Mutex
	knnCache   = map[uintptr][]*knnCacheEntry{}
	knnCacheN  int
)

func floatList(v any) ([]float64, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]float64, 0, len(arr))
	for _, e := range arr {
		f, ok := jsonv.ToFloat(e)
		if !ok {
			return nil, false
		}
		out = append(out, f)
	}
	return out, true
}

func (c *QueryCtx) docVector(field string) ([]float64, bool) {
	return c.docVectorInto(field, nil)
}

func (c *QueryCtx) docVectorInto(field string, dst []float64) ([]float64, bool) {
	vals, present := c.Values(field)
	if !present || len(vals) == 0 {
		return nil, false
	}
	if len(vals) == 1 {
		if f32s, ok := vals[0].([]float32); ok {
			dst = dst[:0]
			for _, x := range f32s {
				dst = append(dst, float64(x))
			}
			return dst, len(dst) > 0
		}
		if arr, ok := vals[0].([]any); ok {
			vals = arr
		}
	}
	dst = dst[:0]
	for _, value := range vals {
		f, ok := jsonv.ToFloat(value)
		if !ok {
			return nil, false
		}
		dst = append(dst, f)
	}
	return dst, true
}

func knnHnswBuildParams(def map[string]any) (m, efConstruction int) {
	m, efConstruction = 16, 100
	method, _ := def["method"].(map[string]any)
	params, _ := method["parameters"].(map[string]any)
	if params == nil {
		return m, efConstruction
	}
	if v, ok := jsonv.ToFloat(params["m"]); ok && v >= 2 {
		m = int(v)
	}
	if v, ok := jsonv.ToFloat(params["ef_construction"]); ok && v >= 1 {
		efConstruction = int(v)
	}
	return m, efConstruction
}

func knnParseErr(reason string) *apierr.Error {
	return &apierr.Error{Type: "parsing_exception", Reason: reason, Status: 400}
}

func (c *QueryCtx) evalKnnField(field string, p map[string]any) (bool, float64, *apierr.Error) {
	var planKey knnPlanKey
	if c.plan != nil && c.NestedRoot == nil {
		planKey = knnPlanKey{c.Idx, reflect.ValueOf(p).UnsafePointer()}
		if result, cached := c.plan.knnResults[planKey]; cached {
			score, match := result.scores[c.ID]
			return match, score * result.boost, nil
		}
	}
	vec, ok := floatList(p["vector"])
	if !ok {
		return false, 0, knnParseErr("[knn] failed to parse field [vector]")
	}
	_, hasK := p["k"]
	_, hasMin := p["min_score"]
	_, hasMax := p["max_distance"]
	set := 0
	for _, b := range []bool{hasK, hasMin, hasMax} {
		if b {
			set++
		}
	}
	if set != 1 {
		return false, 0, apierr.BadRequest("[knn] requires exactly one of k, distance or score to be set")
	}
	boost := 1.0
	if b, ok := jsonv.ToFloat(p["boost"]); ok {
		boost = b
	}
	def, nested := knnFieldDef(c.Idx, field)
	if nested && c.NestedRoot == nil {
		return false, 0, nil
	}
	fi := mapping.KnnInfo(def)
	mParam, efCParam := knnHnswBuildParams(def)
	var vi *model.KnnVectorIndex
	var qNormSq float64
	if c.NestedRoot == nil {
		vi = c.Idx.KnnVectorIndex(field, fi.Space, mParam, efCParam)
		if fi.Space == "cosinesimil" {
			for _, x := range vec {
				qNormSq += x * x
			}
		}
	}
	scratch := make([]float64, 0, len(vec))
	score := func(qc *QueryCtx) (bool, float64, float64) {
		if vi != nil && vi.Dim == len(vec) {
			if slot, ok := vi.IDToSlot[qc.ID]; ok {
				d, s := vi.DistanceAndScore(vec, qNormSq, slot)
				return true, d, s
			}
			return false, 0, 0
		}
		dv, ok := qc.docVectorInto(field, scratch)
		if ok {
			scratch = dv
		}
		if !ok || len(dv) != len(vec) {
			return false, 0, 0
		}
		d, s := knnDistanceScore(fi.Space, vec, dv)
		return true, d, s
	}
	filter, _ := p["filter"].(map[string]any)
	if hasK {
		kf, _ := jsonv.ToFloat(p["k"])
		k := int(kf)
		if k <= 0 || k > 10000 {
			return false, 0, apierr.BadRequest("[knn] requires k to be in the range (0, 10000]")
		}
		if c.NestedRoot != nil {
			return c.knnNestedTopK(p, k, filter, score, boost)
		}
		bounded := !slices.ContainsFunc(vec, func(f float64) bool {
			return !(math.Abs(f) <= math.MaxFloat32)
		})
		efSearch := 0
		if mp, ok := p["method_parameters"].(map[string]any); ok {
			if ef, ok := jsonv.ToFloat(mp["ef_search"]); ok && ef > 0 {
				efSearch = int(ef)
			}
		}
		var scores map[string]float64
		var err *apierr.Error
		if filter == nil && bounded && vi != nil && vi.Dim == len(vec) {
			hits := vi.SearchTopK(vec, k, efSearch)
			scores = make(map[string]float64, len(hits))
			for _, h := range hits {
				scores[h.DocID] = h.Score
			}
		} else {
			scores, err = c.knnTopK(p, k, filter, score, bounded)
			if err != nil {
				return false, 0, err
			}
		}
		if c.plan != nil {
			if c.plan.knnResults == nil {
				c.plan.knnResults = make(map[knnPlanKey]knnPlanResult)
			}
			c.plan.knnResults[planKey] = knnPlanResult{scores, boost}
		}
		s, ok := scores[c.ID]
		if !ok {
			return false, 0, nil
		}
		return true, s * boost, nil
	}
	if filter != nil {
		m, _, err := c.Eval(filter)
		if err != nil || !m {
			return false, 0, err
		}
	}
	ok, d, s := score(c)
	if !ok {
		return false, 0, nil
	}
	if hasMin {
		ms, _ := jsonv.ToFloat(p["min_score"])
		if ms <= 0 {
			return false, 0, apierr.BadRequest("[knn] requires minScore to be greater than 0")
		}
		return s >= ms, s * boost, nil
	}
	md, _ := jsonv.ToFloat(p["max_distance"])
	if filter == nil && fi.Engine == "faiss" {
		// faiss range search excludes the boundary; exact (filtered) search keeps it
		return d < md, s * boost, nil
	}
	return d <= md, s * boost, nil
}

func (c *QueryCtx) knnTopK(p map[string]any, k int, filter map[string]any,
	score func(*QueryCtx) (bool, float64, float64), bounded bool) (map[string]float64, *apierr.Error) {
	var key uintptr
	if c.plan == nil {
		key = reflect.ValueOf(p).Pointer()
		knnCacheMu.Lock()
		for _, entry := range knnCache[key] {
			if entry.idx == c.Idx {
				knnCacheMu.Unlock()
				return entry.scores, nil
			}
		}
		knnCacheMu.Unlock()
	}
	var top *TopScores
	if bounded {
		top = NewTopScores(k)
	}
	var hits []MultiHit
	candidates := slices.All(c.Idx.Order)
	if filter != nil && c.Idx.DeleteTotal == 0 {
		candidates = CandidateDocs(c.Idx, filter)
	}
	for position, id := range candidates {
		doc, ok := c.Idx.DocSource(id)
		if !ok {
			continue
		}
		if _, pending := c.Idx.Pending[id]; pending {
			continue
		}
		qc := QueryCtx{Idx: c.Idx, ID: id, Doc: doc, plan: c.plan, docOrdinal: position + 1}
		if filter != nil {
			m, _, err := qc.Eval(filter)
			if err != nil {
				return nil, err
			}
			if !m {
				continue
			}
		}
		if ok, _, s := score(&qc); ok {
			hit := MultiHit{Id: id, Score: s}
			if top != nil {
				top.Add(hit)
			} else {
				hits = append(hits, hit)
			}
		}
	}
	if top != nil {
		hits, _ = top.Results()
	} else {
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		hits = hits[:min(k, len(hits))]
	}
	out := make(map[string]float64, len(hits))
	for _, hit := range hits {
		out[hit.Id] = hit.Score
	}
	if c.plan == nil {
		knnCacheMu.Lock()
		if knnCacheN > 512 {
			knnCache = map[uintptr][]*knnCacheEntry{}
			knnCacheN = 0
		}
		knnCache[key] = append(knnCache[key], &knnCacheEntry{body: p, idx: c.Idx, scores: out})
		knnCacheN++
		knnCacheMu.Unlock()
	}
	return out, nil
}

// DirectKnnTopK evaluates a top-level non-nested `knn` top-k query directly
// over the cached KnnVectorIndex without iterating all index documents.
// Returns (hits, true, nil) when handled, (nil, false, nil) to fall back.
func DirectKnnTopK(idx *model.Index, query map[string]any) ([]MultiHit, bool, *apierr.Error) {
	if idx == nil || len(query) != 1 {
		return nil, false, nil
	}
	km, ok := query["knn"].(map[string]any)
	if !ok || len(km) != 1 {
		return nil, false, nil
	}
	field, raw, _ := singleEntry(km)
	p, ok := raw.(map[string]any)
	if !ok || p["_name"] != nil {
		return nil, false, nil
	}
	if _, hasK := p["k"]; !hasK {
		return nil, false, nil
	}
	if _, hasMin := p["min_score"]; hasMin {
		return nil, false, nil
	}
	if _, hasMax := p["max_distance"]; hasMax {
		return nil, false, nil
	}
	def, nested := knnFieldDef(idx, field)
	if nested || def == nil {
		return nil, false, nil
	}
	if t, _ := def["type"].(string); t != "knn_vector" {
		return nil, false, nil
	}
	if _, hasFilter := p["filter"]; hasFilter {
		if _, isMap := p["filter"].(map[string]any); !isMap {
			return nil, false, nil
		}
	}
	vec, ok := floatList(p["vector"])
	if !ok || len(vec) == 0 {
		return nil, false, nil
	}
	fi := mapping.KnnInfo(def)
	if fi.DataType != "" && fi.DataType != "float" {
		return nil, false, nil
	}
	if dimF, ok := jsonv.ToFloat(def["dimension"]); ok && int(dimF) > 0 && len(vec) != int(dimF) {
		return nil, false, nil
	}
	if fi.Space == "cosinesimil" {
		allZero := true
		for _, x := range vec {
			if x != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			return nil, false, nil
		}
	}
	kf, _ := jsonv.ToFloat(p["k"])
	k := int(kf)
	if k <= 0 || k > 10000 {
		return nil, false, nil
	}
	bounded := !slices.ContainsFunc(vec, func(f float64) bool {
		return !(math.Abs(f) <= math.MaxFloat32)
	})
	if !bounded {
		return nil, false, nil
	}
	boost := 1.0
	if b, ok := jsonv.ToFloat(p["boost"]); ok {
		boost = b
	}
	mParam, efCParam := knnHnswBuildParams(def)
	vi := idx.KnnVectorIndex(field, fi.Space, mParam, efCParam)
	if vi == nil || vi.Dim != len(vec) {
		return nil, false, nil
	}
	efSearch := 0
	if mp, ok := p["method_parameters"].(map[string]any); ok {
		if ef, ok := jsonv.ToFloat(mp["ef_search"]); ok && ef > 0 {
			efSearch = int(ef)
		}
	}

	var khits []model.KnnHit
	if filter, hasFilter := p["filter"].(map[string]any); hasFilter {
		var filterOK bool
		khits, filterOK = searchFilteredKnn(idx, vi, vec, k, filter)
		if !filterOK {
			return nil, false, nil
		}
	} else {
		khits = vi.SearchTopK(vec, k, efSearch)
	}

	out := make([]MultiHit, len(khits))
	for i, h := range khits {
		out[i] = MultiHit{
			Idx:   idx,
			Id:    h.DocID,
			Score: h.Score * boost,
		}
	}
	return out, true, nil
}

func searchFilteredKnn(idx *model.Index, vi *model.KnnVectorIndex, vec []float64, k int, filter map[string]any) ([]model.KnnHit, bool) {
	// Vector slots follow index order. They equal ordinals when no documents
	// were skipped while building the vector index.
	dense := vi.Len() == len(idx.Order)
	visitOrdinal := func(ordinal int32, visit func(int)) {
		if dense {
			visit(int(ordinal))
		} else if slot, exists := vi.IDToSlot[idx.Order[ordinal]]; exists {
			visit(slot)
		}
	}
	if ordinals, _, exact := ExactKeywordPostings(idx, filter); exact {
		return vi.SearchTopKCandidates(vec, k, func(visit func(int)) {
			for _, ordinal := range ordinals {
				visitOrdinal(ordinal, visit)
			}
		}), true
	}
	if df, direct := PrepareDirectFilter(idx, filter); direct {
		hasPending := len(idx.Pending) > 0
		allLive := !hasPending && len(idx.Docs) == len(idx.Order)
		return vi.SearchTopKCandidates(vec, k, func(visit func(int)) {
			df.ForEachMatch(idx, allLive, hasPending, func(ordinal int32) {
				visitOrdinal(ordinal, visit)
			})
		}), true
	}

	var plan QueryPlan
	evalTop, prepErr := plan.PrepareTopQuery(idx, filter)
	if prepErr != nil {
		return nil, false
	}
	var filterErr *apierr.Error
	hits := vi.SearchTopKCandidates(vec, k, func(visit func(int)) {
		for pos, id := range CandidateDocs(idx, filter) {
			slot, ok := vi.IDToSlot[id]
			if !ok {
				continue
			}
			qc := plan.ForDocOrdinal(idx, id, nil, pos+1)
			var matched bool
			if evalTop != nil {
				matched, _, filterErr = evalTop(qc)
			} else {
				matched, _, filterErr = qc.Eval(filter)
			}
			if filterErr != nil {
				return
			}
			if matched {
				visit(slot)
			}
		}
	})
	return hits, filterErr == nil
}
