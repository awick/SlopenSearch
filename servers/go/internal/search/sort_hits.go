package search

import (
	"math"
	"runtime"
	"sort"
	"sync"

	"slopensearch/internal/apierr"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

// ValidateSortSpecs checks the sort against each index's mappings, as each
// shard builds it, and fails when any index fails it.
func ValidateSortSpecs(specs []SortSpec, indices []*model.Index) *apierr.Error {
	failed, err := SortFailures(specs, indices)
	if err != nil {
		return err
	}
	if len(failed) > 0 {
		return SortFailureError(specs, indices, failed)
	}
	return nil
}

// SortFailures gives, for each index the sort fails on, the first sort in
// order that fails there. A sort that fails the request itself (on a
// knn_vector field) is returned as the error.
func SortFailures(specs []SortSpec, indices []*model.Index) ([]IndexFailure, *apierr.Error) {
	var failed []IndexFailure
	for _, idx := range indices {
		for _, sp := range specs {
			if err := CheckKnnSort(idx, sp.Field); err != nil {
				return nil, err
			}
		}
	}
	for _, idx := range indices {
		for _, sp := range specs {
			if cause := sortShardFailure(sp, idx); cause != nil {
				failed = append(failed, IndexFailure{Index: idx, Cause: cause})
				break
			}
		}
	}
	return failed, nil
}

// sortShardFailure is the exception building the sort on idx fails with, nil
// when it builds.
func sortShardFailure(sp SortSpec, idx *model.Index) *apierr.Error {
	switch sp.Field {
	case "_score", "_doc", "_id", "_index", "_script", "_shard_doc":
		return nil
	case "_geo_distance":
		def, ok := mapping.FieldDef(idx, sp.GeoField)
		if t, _ := def["type"].(string); (!ok || t != "geo_point") && !sp.GeoIgnore {
			return &apierr.Error{Type: "illegal_argument_exception",
				Reason: "failed to find mapper for [" + sp.GeoField + "] for geo distance based sort"}
		}
		return nil
	}
	def, ok := mapping.FieldDef(idx, sp.Field)
	if !ok && !SortFieldMapped(idx, sp.Field) {
		if sp.Unmapped != "" {
			return nil
		}
		return &apierr.Error{Type: "query_shard_exception",
			Reason: "No mapping found for [" + sp.Field + "] in order to sort on"}
	}
	if sp.NestedPath != "" {
		if reason, _ := NestedPathFailure(idx, sp.NestedPath); reason != "" {
			return &apierr.Error{Type: "query_shard_exception", Reason: reason}
		}
	}
	if !ok {
		return nil
	}
	t, _ := def["type"].(string)
	if sp.Mode == "avg" || sp.Mode == "sum" || sp.Mode == "median" {
		// the types with numeric field data
		if !mapping.IsNumericType(t) && t != "date_nanos" && t != "unsigned_long" && t != "boolean" {
			return &apierr.Error{Type: "query_shard_exception",
				Reason: "we only support AVG, MEDIAN and SUM on number based fields"}
		}
	}
	reason := ""
	switch t {
	case "text", "match_only_text":
		if fd, _ := def["fielddata"].(bool); !fd {
			reason = "Text fields are not optimised for operations that require per-document field data like aggregations and sorting, so these operations are disabled by default. Please use a keyword field instead. Alternatively, set fielddata=true on [" + sp.Field + "] in order to load field data by uninverting the inverted index. Note that this can use significant memory."
		}
	case "geo_shape":
		reason = "can't sort on geo_shape field without using specific sorting feature, like geo_distance"
	case "rank_feature", "rank_features":
		reason = "[rank_feature] fields do not support sorting, scripting or aggregating"
	}
	if reason != "" {
		return &apierr.Error{Type: "illegal_argument_exception", Reason: reason}
	}
	if err := CheckDocValuesLoadable(idx, sp.Field); err != nil {
		return err.CausedBy
	}
	return nil
}

// SortFailureError is the error of a search whose sort fails on the indices
// in failed. The failure is found in the can_match phase when there is more
// than one shard and a field sort comes first, else in the query phase.
func SortFailureError(specs []SortSpec, indices []*model.Index, failed []IndexFailure) *apierr.Error {
	shards := 0
	for _, idx := range indices {
		shards += idx.NumShards()
	}
	phase := "query"
	if shards > 1 && len(specs) > 0 {
		switch specs[0].Field {
		case "_score", "_geo_distance", "_script":
		default:
			phase = "can_match"
		}
	}
	return IndexFailuresError(indices, failed, phase)
}

// CanStreamTopSort reports whether specs can be collected incrementally in a
// fixed-size top-K heap during candidate evaluation.
func CanStreamTopSort(specs []SortSpec) bool {
	if len(specs) == 0 {
		return false
	}
	for _, sp := range specs {
		if sp.Field == "_script" {
			return false
		}
	}
	return true
}

// TopSortCollector maintains a bounded top-K heap in sort order while counting
// all matching documents (including those filtered out by search_after).
type TopSortCollector struct {
	limit      int
	total      int
	specs      []SortSpec
	after      []any
	top        topSortHeap
	hits       []MultiHit
	preBuilt   bool
	preResults []MultiHit
}

// SetResults installs pre-computed top-K results (e.g. from parallel collection).
func (c *TopSortCollector) SetResults(hits []MultiHit, total int) {
	c.preBuilt = true
	c.preResults = hits
	c.total = total
}

func NewTopSortCollector(limit int, specs []SortSpec, after []any) *TopSortCollector {
	n := len(specs)
	return &TopSortCollector{
		limit: limit,
		specs: specs,
		after: after,
		top: topSortHeap{
			specs: specs,
			keys:  make([]sortKey, (limit+1)*n),
			pos:   make([]int, limit+1),
			slots: make([]int, 0, limit),
		},
		hits: make([]MultiHit, 0, limit),
	}
}

func (c *TopSortCollector) Add(hit MultiHit) {
	pos := c.total
	c.total++
	if len(c.after) > 0 && !IsAfter(hit, c.specs, c.after) {
		return
	}
	if c.limit == 0 {
		return
	}
	n := len(c.specs)
	if len(c.hits) < c.limit {
		slot := len(c.hits)
		c.hits = append(c.hits, hit)
		c.top.pos[slot] = pos
		for i, sp := range c.specs {
			c.top.keys[slot*n+i] = keyForHit(hit, sp)
		}
		c.top.slots = append(c.top.slots, slot)
		if len(c.hits) == c.limit {
			c.top.initHeap()
		}
		return
	}
	last := c.top.slots[0]
	sp0 := c.specs[0]
	k0 := keyForHit(hit, sp0)
	cmp0 := compareSortKeys(k0, c.top.keys[last*n], sp0)
	if cmp0 != 0 {
		if !sortBefore(cmp0, sp0.Desc) {
			return
		}
		c.top.keys[last*n] = k0
		for j := 1; j < n; j++ {
			c.top.keys[last*n+j] = keyForHit(hit, c.specs[j])
		}
		c.top.pos[last] = pos
		c.hits[last] = hit
		c.top.siftDown(0)
		return
	}
	c.top.pos[c.limit] = pos
	c.top.keys[c.limit*n] = k0
	for j := 1; j < n; j++ {
		c.top.keys[c.limit*n+j] = keyForHit(hit, c.specs[j])
	}
	if !c.top.before(c.limit, last) {
		return
	}
	copy(c.top.keys[last*n:(last+1)*n], c.top.keys[c.limit*n:])
	c.top.pos[last] = pos
	c.hits[last] = hit
	c.top.siftDown(0)
}

// AddOrdinal is a fast path for Add when the caller only has a 0-based ordinal
// into idx.Order and no score is needed. When the primary sort spec has a
// prepared numeric column, rejected documents (both before search_after and
// worse than the heap) usually avoid idx.Order[ord] and MultiHit construction.
func (c *TopSortCollector) AddOrdinal(idx *model.Index, ord int32) {
	if c.limit > 0 {
		sp0 := c.specs[0]
		if sp0.numeric != nil {
			if bits, present, handled := sp0.numeric.column.RawBits(int(ord)); handled {
				pos := c.total
				c.total++
				if len(c.after) > 0 && !c.ordinalIsAfter(idx, ord, bits, present) {
					return
				}
				n := len(c.specs)
				var k0 sortKey
				if !present {
					k0 = sortKey{missing: true}
				} else if sp0.numeric.floating {
					k0 = sortKey{fltVal: math.Float64frombits(bits), kind: sortKeyFloat, valid: true}
				} else {
					k0 = sortKey{intVal: int64(bits), kind: sortKeyInt, valid: true}
				}
				if len(c.hits) < c.limit {
					slot := len(c.hits)
					hit := MultiHit{Idx: idx, Id: idx.Order[ord], DocOrdinal: int(ord) + 1}
					c.hits = append(c.hits, hit)
					c.top.pos[slot] = pos
					c.top.keys[slot*n] = k0
					for j := 1; j < n; j++ {
						c.top.keys[slot*n+j] = keyForHit(hit, c.specs[j])
					}
					c.top.slots = append(c.top.slots, slot)
					if len(c.hits) == c.limit {
						c.top.initHeap()
					}
					return
				}
				last := c.top.slots[0]
				cmp0 := compareSortKeys(k0, c.top.keys[last*n], sp0)
				if cmp0 != 0 {
					if !sortBefore(cmp0, sp0.Desc) {
						return
					}
					hit := MultiHit{Idx: idx, Id: idx.Order[ord], DocOrdinal: int(ord) + 1}
					c.top.keys[last*n] = k0
					for j := 1; j < n; j++ {
						c.top.keys[last*n+j] = keyForHit(hit, c.specs[j])
					}
					c.top.pos[last] = pos
					c.hits[last] = hit
					c.top.siftDown(0)
					return
				}
				hit := MultiHit{Idx: idx, Id: idx.Order[ord], DocOrdinal: int(ord) + 1}
				c.top.pos[c.limit] = pos
				c.top.keys[c.limit*n] = k0
				for j := 1; j < n; j++ {
					c.top.keys[c.limit*n+j] = keyForHit(hit, c.specs[j])
				}
				if !c.top.before(c.limit, last) {
					return
				}
				copy(c.top.keys[last*n:(last+1)*n], c.top.keys[c.limit*n:])
				c.top.pos[last] = pos
				c.hits[last] = hit
				c.top.siftDown(0)
				return
			}
		}
	}
	c.Add(MultiHit{Idx: idx, Id: idx.Order[ord], DocOrdinal: int(ord) + 1})
}

func (c *TopSortCollector) ordinalIsAfter(idx *model.Index, ord int32, bits uint64, present bool) bool {
	specs, after := c.specs, c.after
	if present {
		if cmp, prepared := specs[0].numeric.compareAfter(bits); prepared {
			if cmp != 0 {
				return sortBefore(cmp, !specs[0].Desc)
			}
			specs, after = specs[1:], after[1:]
			if len(after) == 0 {
				return false
			}
		}
	}
	hit := MultiHit{Idx: idx, Id: idx.Order[ord], DocOrdinal: int(ord) + 1}
	return IsAfter(hit, specs, after)
}

func (c *TopSortCollector) Results() ([]MultiHit, int) {
	if c.preBuilt {
		return c.preResults, c.total
	}
	if len(c.top.slots) == 0 {
		return nil, c.total
	}
	if len(c.hits) < c.limit {
		c.top.initHeap()
	}
	sort.Sort(sort.Reverse(&c.top))
	selected := make([]MultiHit, len(c.top.slots))
	for i, slot := range c.top.slots {
		selected[i] = c.hits[slot]
	}
	return selected, c.total
}

// EvalMatchAllTopSortParallel collects the top `limit` hits of a match_all
// query across all live documents of idx in parallel across GOMAXPROCS workers
// when the primary sort spec is backed by a NumericSortColumn.
func EvalMatchAllTopSortParallel(idx *model.Index, limit int, specs []SortSpec, after []any) ([]MultiHit, int) {
	n := len(idx.Order)
	if n == 0 {
		return nil, 0
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > 8 {
		workers = 8
	}
	if n < 4096 || workers <= 1 || len(specs) == 0 || specs[0].numeric == nil {
		col := NewTopSortCollector(limit, specs, after)
		for ord := 0; ord < n; ord++ {
			col.AddOrdinal(idx, int32(ord))
		}
		return col.Results()
	}

	type partRes struct {
		hits []MultiHit
	}
	parts := make([]partRes, workers)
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
		go func(wi, s, e int) {
			defer wg.Done()
			col := NewTopSortCollector(limit, specs, after)
			for ord := s; ord < e; ord++ {
				col.AddOrdinal(idx, int32(ord))
			}
			h, _ := col.Results()
			parts[wi] = partRes{hits: h}
		}(w, start, end)
	}
	wg.Wait()

	merged := NewTopSortCollector(limit, specs, nil)
	for i := range parts {
		for _, h := range parts[i].hits {
			merged.Add(h)
		}
	}
	hits, _ := merged.Results()
	return hits, n
}

func prepareSort(hits []MultiHit, specs []SortSpec, indices []*model.Index) *apierr.Error {
	if err := ValidateSortSpecs(specs, indices); err != nil {
		return err
	}
	for i := range specs {
		sp := &specs[i]
		if sp.Field != "_script" {
			continue
		}
		ctxName := "number_sort"
		if sp.ScriptType == "string" {
			ctxName = "string_sort"
		}
		cs, se, ae := PrepareScript(sp.ScriptRaw, ctxName)
		if se != nil || ae != nil {
			return ScriptFailure(indices[0], se, ae, false)
		}
		sp.ScriptVals = map[string]any{}
		for _, h := range hits {
			v, rerr := cs.Run(NewQueryCtxForDoc(h.Idx, h.Id, h.Doc), RunOpts{Score: h.Score})
			if rerr != nil {
				return ScriptShardError(h.Idx, rerr)
			}
			if ctxName == "number_sort" {
				v = painless.F64(v)
			}
			sp.ScriptVals[h.Idx.Name+"\x00"+h.Id] = v
		}
	}
	return nil
}

// SortHits validates the sort and returns up to limit hits in stable order.
// A negative limit retains all hits.
func SortHits(hits []MultiHit, specs []SortSpec, indices []*model.Index, limit int) ([]MultiHit, *apierr.Error) {
	if err := prepareSort(hits, specs, indices); err != nil {
		return nil, err
	}
	if limit == 0 {
		return hits[:0], nil
	}
	if len(hits) > 1 && len(specs) > 0 {
		const maxSortKeys = 1 << 20
		if limit > 0 && limit <= len(hits)/4 && len(specs) <= maxSortKeys/(limit+1) {
			return topSortHits(hits, specs, limit), nil
		}
		if len(specs) > 1 && len(specs) > maxSortKeys/len(hits) {
			sort.SliceStable(hits, func(i, j int) bool {
				for _, spec := range specs {
					if cmp := compareSortSpec(hits[i], hits[j], spec); cmp != 0 {
						return sortBefore(cmp, spec.Desc)
					}
				}
				return false
			})
		} else {
			keys := make([]sortKey, 0, len(hits)*len(specs))
			for _, hit := range hits {
				for _, spec := range specs {
					keys = append(keys, keyForHit(hit, spec))
				}
			}
			sort.Stable(hitsWithSortKeys{hits, specs, keys})
		}
	}
	if limit > 0 && limit < len(hits) {
		hits = hits[:limit]
	}
	return hits, nil
}

func topSortHits(hits []MultiHit, specs []SortSpec, limit int) []MultiHit {
	top := topSortHeap{
		specs: specs,
		keys:  make([]sortKey, (limit+1)*len(specs)),
		pos:   make([]int, limit+1),
		slots: make([]int, limit),
	}
	fill := func(slot, pos int) {
		top.pos[slot] = pos
		for i, spec := range specs {
			top.keys[slot*len(specs)+i] = keyForHit(hits[pos], spec)
		}
	}
	for i := range limit {
		top.slots[i] = i
		fill(i, i)
	}
	top.initHeap()
	n := len(specs)
	sp0 := specs[0]
	for i := limit; i < len(hits); i++ {
		last := top.slots[0]
		k0 := keyForHit(hits[i], sp0)
		cmp0 := compareSortKeys(k0, top.keys[last*n], sp0)
		if cmp0 != 0 && !sortBefore(cmp0, sp0.Desc) {
			continue
		}
		top.pos[limit] = i
		top.keys[limit*n] = k0
		for j := 1; j < n; j++ {
			top.keys[limit*n+j] = keyForHit(hits[i], specs[j])
		}
		if cmp0 == 0 && !top.before(limit, last) {
			continue
		}
		copy(top.keys[last*n:(last+1)*n], top.keys[limit*n:])
		top.pos[last] = i
		top.siftDown(0)
	}
	sort.Sort(sort.Reverse(&top))
	selected := make([]MultiHit, limit)
	for i, slot := range top.slots {
		selected[i] = hits[top.pos[slot]]
	}
	return selected
}

type topSortHeap struct {
	specs []SortSpec
	keys  []sortKey
	pos   []int
	slots []int
}

func (h *topSortHeap) Len() int           { return len(h.slots) }
func (h *topSortHeap) Less(i, j int) bool { return h.before(h.slots[j], h.slots[i]) }
func (h *topSortHeap) Swap(i, j int)      { h.slots[i], h.slots[j] = h.slots[j], h.slots[i] }
func (*topSortHeap) Push(any)             { panic("top sort heap has fixed size") }
func (*topSortHeap) Pop() any             { panic("top sort heap has fixed size") }

func (h *topSortHeap) initHeap() {
	for i := len(h.slots)/2 - 1; i >= 0; i-- {
		h.siftDown(i)
	}
}

func (h *topSortHeap) siftDown(i int) {
	slots := h.slots
	n := len(slots)
	slot := slots[i]
	for {
		j1 := 2*i + 1
		if j1 >= n {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n && h.before(slots[j1], slots[j2]) {
			j = j2
		}
		if !h.before(slot, slots[j]) {
			break
		}
		slots[i] = slots[j]
		i = j
	}
	slots[i] = slot
}

func (h *topSortHeap) before(i, j int) bool {
	ns := len(h.specs)
	a, b := i*ns, j*ns
	for k := 0; k < ns; k++ {
		ka, kb := h.keys[a+k], h.keys[b+k]
		spec := h.specs[k]
		if ka.kind == sortKeyInt && kb.kind == sortKeyInt {
			if ka.intVal != kb.intVal {
				if spec.Desc {
					return ka.intVal > kb.intVal
				}
				return ka.intVal < kb.intVal
			}
			continue
		}
		if ka.kind == sortKeyFloat && kb.kind == sortKeyFloat {
			if ka.fltVal != kb.fltVal {
				if spec.Desc {
					return ka.fltVal > kb.fltVal
				}
				return ka.fltVal < kb.fltVal
			}
			continue
		}
		if cmp := compareSortKeys(ka, kb, spec); cmp != 0 {
			return sortBefore(cmp, spec.Desc)
		}
	}
	return h.pos[i] < h.pos[j]
}

type hitsWithSortKeys struct {
	hits  []MultiHit
	specs []SortSpec
	keys  []sortKey
}

func (h hitsWithSortKeys) Len() int { return len(h.hits) }

func (h hitsWithSortKeys) Less(i, j int) bool {
	a, b := i*len(h.specs), j*len(h.specs)
	for k, spec := range h.specs {
		cmp := compareSortKeys(h.keys[a+k], h.keys[b+k], spec)
		if cmp != 0 {
			return sortBefore(cmp, spec.Desc)
		}
	}
	return false
}

func sortBefore(cmp int, desc bool) bool {
	if desc {
		return cmp > 0
	}
	return cmp < 0
}

func (h hitsWithSortKeys) Swap(i, j int) {
	h.hits[i], h.hits[j] = h.hits[j], h.hits[i]
	a, b := i*len(h.specs), j*len(h.specs)
	for k := range h.specs {
		h.keys[a+k], h.keys[b+k] = h.keys[b+k], h.keys[a+k]
	}
}
