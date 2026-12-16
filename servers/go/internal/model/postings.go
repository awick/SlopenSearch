package model

import "sync"

// Posting locates a document in the order used by a search view.
type Posting struct {
	ID      string
	Ordinal int
}

type searchCacheGeneration struct {
	values  uint64
	refresh uint64
	mapping int64
	seq     int64
}

type fieldPostingsCache struct {
	mu      sync.Mutex
	clean   postingsView
	pending postingsView
	changes map[string]DocFieldValues
	writes  uint64
}

type postingsKey struct{ field, variant string }

type postingsView struct {
	generation searchCacheGeneration
	fields     map[postingsKey]postingsField
	textStats  map[postingsKey]*TextFieldStats
}

// TextTermPosting stores a 0-based ordinal into Index.Order and its term
// frequency in that document. Pointer-free so the Go GC skips scanning it.
type TextTermPosting struct {
	Ord int32
	TF  uint32
}

// TextFieldStats holds compact corpus and per-document BM25 statistics for one
// analyzed text field of a search view.
type TextFieldStats struct {
	N        int
	SumDL    float64
	DocLen   []uint32
	Terms    map[string][]TextTermPosting
	Ordinals map[string][]int32
}

// TermOrdinals returns the cached sorted document ordinals map derived from
// Terms (building it once on demand without re-tokenizing documents).
func (s *TextFieldStats) TermOrdinals() map[string][]int32 {
	if s == nil {
		return nil
	}
	if s.Ordinals != nil {
		return s.Ordinals
	}
	ords := make(map[string][]int32, len(s.Terms))
	for term, list := range s.Terms {
		out := make([]int32, len(list))
		for i, p := range list {
			out[i] = p.Ord
		}
		ords[term] = out
	}
	s.Ordinals = ords
	return ords
}

// TermFreq returns the term frequency of term in the document at ordinal ord
// using binary search over the sorted postings slice.
func (s *TextFieldStats) TermFreq(term string, ord int32) uint32 {
	list := s.Terms[term]
	lo, hi := 0, len(list)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if list[mid].Ord < ord {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(list) && list[lo].Ord == ord {
		return list[lo].TF
	}
	return 0
}

type postingsVisitor func([]any, func(string)) bool

type postingsField struct {
	terms map[string][]int32
	count int
	visit postingsVisitor
}

const maxPostings = 32 << 20

func (idx *Index) searchCacheGeneration() searchCacheGeneration {
	return searchCacheGeneration{idx.DVGen, idx.refreshGen, idx.MappingVersion, idx.NextSeq}
}

// TrackPostingWrite records the previous values before changing doc values.
// The caller holds the exclusive index state lock.
func (idx *Index) TrackPostingWrite(id string) {
	cache := &idx.postings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if len(cache.clean.fields) == 0 {
		return
	}
	if cache.changes == nil {
		cache.changes = make(map[string]DocFieldValues)
	}
	cache.writes++
	if _, known := cache.changes[id]; !known {
		if len(cache.changes) == 16_384 {
			cache.clean = postingsView{}
			cache.changes, cache.writes = nil, 0
			return
		}
		cache.changes[id] = idx.DocValues[id]
	}
}

// ResetPostings discards the baseline when doc values are rebuilt or existing
// document positions change. The caller holds the exclusive state lock.
func (idx *Index) ResetPostings() {
	cache := &idx.postings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.clean, cache.pending = postingsView{}, postingsView{}
	cache.changes, cache.writes = nil, 0
}

// FieldPostings returns immutable sorted document ordinals (into idx.Order)
// for one field of the current view.
// The caller holds the index state lock and has entered the search view.
// A nil map asks the caller to scan, including for point-in-time snapshots and
// documents whose indexed values need rebuilding.
func (idx *Index) FieldPostings(field, variant string, visit func([]any, func(string)) bool) map[string][]int32 {
	if idx.DVGen&snapshotGenerationMask != 0 || (idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.postings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	view := &cache.clean
	if idx.HasStale() || len(idx.Pending) != 0 {
		if cache.clean.generation.refresh == gen.refresh && cache.clean.generation.mapping == gen.mapping &&
			(gen.values&^searchViewGenerationMask)-cache.clean.generation.values == cache.writes {
			if entry, cached := cache.clean.fields[postingsKey{field, variant}]; cached {
				return entry.terms
			}
		}
		view = &cache.pending
		if view.generation.refresh != gen.refresh || view.generation.mapping != gen.mapping {
			view.fields = nil
			view.textStats = nil
		}
	} else {
		cache.pending = postingsView{}
		if view.generation != gen {
			if view.generation.mapping != gen.mapping || gen.values-view.generation.values != cache.writes ||
				!idx.updatePostings(view, cache.changes) {
				view.fields = nil
			}
			view.textStats = nil
			cache.changes, cache.writes = nil, 0
		}
	}
	view.generation = gen
	if view.fields == nil {
		view.fields = make(map[postingsKey]postingsField)
	}
	key := postingsKey{field, variant}
	if entry, cached := view.fields[key]; cached {
		return entry.terms
	}
	// Keep the working set bounded when searches move between many fields.
	if len(view.fields) >= 8 {
		clear(view.fields)
	}
	entry := idx.buildPostings(field, visit)
	view.fields[key] = entry
	return entry.terms
}

// TextFieldStats returns compact BM25 term frequencies, document lengths, and
// corpus totals for one analyzed field of the current search view.
func (idx *Index) TextFieldStats(field, analyzer string, visit func([]any, func(string)) bool) *TextFieldStats {
	if idx.DVGen&snapshotGenerationMask != 0 || (idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.postings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	view := &cache.clean
	if idx.HasStale() || len(idx.Pending) != 0 {
		if cache.clean.generation.refresh == gen.refresh && cache.clean.generation.mapping == gen.mapping &&
			(gen.values&^searchViewGenerationMask)-cache.clean.generation.values == cache.writes {
			if st, cached := cache.clean.textStats[postingsKey{field, analyzer}]; cached {
				return st
			}
		}
		view = &cache.pending
		if view.generation.refresh != gen.refresh || view.generation.mapping != gen.mapping {
			view.fields = nil
			view.textStats = nil
		}
	} else {
		cache.pending = postingsView{}
		if view.generation != gen {
			if view.generation.mapping != gen.mapping || gen.values-view.generation.values != cache.writes ||
				!idx.updatePostings(view, cache.changes) {
				view.fields = nil
			}
			view.textStats = nil
			cache.changes, cache.writes = nil, 0
		}
	}
	view.generation = gen
	if view.textStats == nil {
		view.textStats = make(map[postingsKey]*TextFieldStats)
	}
	key := postingsKey{field, analyzer}
	if st, cached := view.textStats[key]; cached {
		return st
	}
	if len(view.textStats) >= 8 {
		clear(view.textStats)
	}
	st := idx.buildTextFieldStats(field, visit)
	view.textStats[key] = st
	return st
}

func (idx *Index) buildTextFieldStats(field string, visit postingsVisitor) *TextFieldStats {
	terms := make(map[string][]TextTermPosting)
	docLen := make([]uint32, len(idx.Order))
	n := 0
	sumDL := 0.0
	count := 0
	var buf [1]any
	for ordinal, id := range idx.Order {
		if _, live := idx.Docs[id]; !live {
			continue
		}
		if _, pending := idx.Pending[id]; pending {
			continue
		}
		values, indexed := idx.DocValues[id]
		if !indexed {
			return nil
		}
		fvals, _ := values.GetInto(field, &buf)
		if len(fvals) == 0 {
			continue
		}
		n++
		ord32 := int32(ordinal)
		var dl uint32
		tooLarge := false
		if !visit(fvals, func(term string) {
			dl++
			list := terms[term]
			if k := len(list); k > 0 && list[k-1].Ord == ord32 {
				list[k-1].TF++
				return
			}
			if count == maxPostings {
				tooLarge = true
				return
			}
			terms[term] = append(list, TextTermPosting{Ord: ord32, TF: 1})
			count++
		}) || tooLarge {
			return nil
		}
		docLen[ordinal] = dl
		sumDL += float64(dl)
	}
	return &TextFieldStats{N: n, SumDL: sumDL, DocLen: docLen, Terms: terms}
}

func (idx *Index) buildPostings(field string, visit postingsVisitor) postingsField {
	fieldMap := make(map[string][]int32)
	count := 0
	for ordinal, id := range idx.Order {
		if _, live := idx.Docs[id]; !live {
			continue
		}
		if _, pending := idx.Pending[id]; pending {
			continue
		}
		values, indexed := idx.DocValues[id]
		if !indexed {
			return postingsField{}
		}
		ord32 := int32(ordinal)
		tooLarge := false
		var buf [1]any
		fvals, _ := values.GetInto(field, &buf)
		if !visit(fvals, func(term string) {
			postings := fieldMap[term]
			if len(postings) == 0 || postings[len(postings)-1] != ord32 {
				if count == maxPostings {
					tooLarge = true
					return
				}
				fieldMap[term] = append(postings, ord32)
				count++
			}
		}) || tooLarge {
			return postingsField{}
		}
	}
	return postingsField{terms: fieldMap, count: count, visit: visit}
}

func (idx *Index) updatePostings(view *postingsView, changes map[string]DocFieldValues) bool {
	if len(changes) == 0 || len(view.fields) == 0 {
		return true
	}
	positions := make([]Posting, 0, len(changes))
	seen := make(map[string]bool, len(changes))
	for ordinal, id := range idx.Order {
		if _, changed := changes[id]; changed {
			if seen[id] {
				return false
			}
			seen[id] = true
			positions = append(positions, Posting{id, ordinal})
		}
	}
	for key, entry := range view.fields {
		if entry.terms == nil || !idx.updatePostingField(key.field, &entry, positions, changes) {
			delete(view.fields, key)
			continue
		}
		view.fields[key] = entry
	}
	return true
}

func (idx *Index) updatePostingField(field string, entry *postingsField, positions []Posting, changes map[string]DocFieldValues) bool {
	affected := make(map[string][]int32)
	var buf [1]any
	for id, old := range changes {
		if _, live := idx.Docs[id]; !live && old.IsNil() {
			continue
		}
		fvals, _ := old.GetInto(field, &buf)
		if !entry.visit(fvals, func(term string) { affected[term] = nil }) {
			return false
		}
	}
	for _, posting := range positions {
		if _, live := idx.Docs[posting.ID]; !live {
			continue
		}
		dv, found := idx.DocValues[posting.ID]
		ord32 := int32(posting.Ordinal)
		fvals, _ := dv.GetInto(field, &buf)
		if !found || !entry.visit(fvals, func(term string) {
			list := affected[term]
			if len(list) == 0 || list[len(list)-1] != ord32 {
				affected[term] = append(list, ord32)
			}
		}) {
			return false
		}
	}
	for term, added := range affected {
		old := entry.terms[term]
		if len(old) == 0 && len(added) == 0 {
			continue
		}
		updated := make([]int32, 0, len(old)+len(added))
		for _, ord := range old {
			if int(ord) >= len(idx.Order) {
				return false
			}
			if _, changed := changes[idx.Order[ord]]; changed {
				continue
			}
			for len(added) > 0 && added[0] < ord {
				updated = append(updated, added[0])
				added = added[1:]
			}
			updated = append(updated, ord)
		}
		updated = append(updated, added...)
		entry.count += len(updated) - len(old)
		if len(updated) == 0 {
			delete(entry.terms, term)
		} else {
			entry.terms[term] = updated
		}
	}
	return entry.count <= maxPostings
}
