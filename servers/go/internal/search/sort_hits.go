package search

import (
	"container/heap"
	"sort"

	"slopensearch/internal/apierr"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/painless"
)

func prepareSort(hits []MultiHit, specs []SortSpec, indices []*model.Index) *apierr.Error {
	for _, sp := range specs {
		if sp.Field == "_score" || sp.Field == "_doc" || sp.Field == "_id" || sp.Field == "_index" || sp.Field == "_script" || sp.Field == "_shard_doc" {
			continue
		}
		for _, idx := range indices {
			if sp.Field == "_geo_distance" {
				def, ok := mapping.FieldDef(idx, sp.GeoField)
				t, _ := def["type"].(string)
				if (!ok || t != "geo_point") && !sp.GeoIgnore {
					reason := "failed to find mapper for [" + sp.GeoField + "] for geo distance based sort"
					return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
						Reason: reason, Phase: "query",
						RootCause: &apierr.Error{Type: "query_shard_exception", Reason: reason}}
				}
				continue
			}
			if sp.NestedPath != "" {
				def, ok := mapping.FieldDef(idx, sp.NestedPath)
				t, _ := def["type"].(string)
				if !ok || t != "nested" {
					reason := "[nested] failed to find nested object under path [" + sp.NestedPath + "]"
					return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
						Reason: reason, Phase: "query",
						RootCause: &apierr.Error{Type: "query_shard_exception", Reason: reason}}
				}
			}
			if sp.Mode == "avg" || sp.Mode == "sum" || sp.Mode == "median" {
				if def, ok := mapping.FieldDef(idx, sp.Field); ok {
					t, _ := def["type"].(string)
					if !mapping.IsNumericType(t) && t != "date" {
						reason := "we only support AVG, MEDIAN and SUM on number based fields"
						return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
							Reason: reason, Phase: "query",
							RootCause: &apierr.Error{Type: "query_shard_exception", Reason: reason}}
					}
				}
			}
			if def, ok := mapping.FieldDef(idx, sp.Field); ok {
				t, _ := def["type"].(string)
				fd, _ := def["fielddata"].(bool)
				if (t == "text" || t == "match_only_text") && !fd {
					reason := "Text fields are not optimised for operations that require per-document field data like aggregations and sorting, so these operations are disabled by default. Please use a keyword field instead. Alternatively, set fielddata=true on [" + sp.Field + "] in order to load field data by uninverting the inverted index. Note that this can use significant memory."
					return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
						Reason: "all shards failed", Phase: "query",
						RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
						CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
				}
				if t == "geo_shape" {
					reason := "can't sort on geo_shape field without using specific sorting feature, like geo_distance"
					return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
						Reason: "all shards failed", Phase: "query",
						RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
						CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
				}
				if t == "rank_feature" || t == "rank_features" {
					reason := "[rank_feature] fields do not support sorting, scripting or aggregating"
					return &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
						Reason: "all shards failed", Phase: "query",
						RootCause: &apierr.Error{Type: "illegal_argument_exception", Reason: reason},
						CausedBy:  &apierr.Error{Type: "illegal_argument_exception", Reason: reason}}
				}
			}
			if err := CheckDocValuesLoadable(idx, sp.Field); err != nil {
				return err
			}
		}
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
	heap.Init(&top)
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
		heap.Fix(&top, 0)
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

func (h *topSortHeap) before(i, j int) bool {
	a, b := i*len(h.specs), j*len(h.specs)
	for k, spec := range h.specs {
		if cmp := compareSortKeys(h.keys[a+k], h.keys[b+k], spec); cmp != 0 {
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
