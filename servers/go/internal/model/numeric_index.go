package model

import (
	"math"
	"slices"
	"sort"
	"sync"
)

// NumericEntry is one indexed numeric or date value in a search view.
type NumericEntry struct {
	Val     float64
	Ordinal int
	ID      string
}

// NumericRangeIndex holds all numeric/date values of one field sorted by value
// so range queries can narrow candidates with binary search instead of scanning.
type NumericRangeIndex struct {
	entries []NumericEntry
}

// QueryRange returns postings in document order for all documents that have at
// least one value in [lo, hi].
func (n *NumericRangeIndex) QueryRange(lo, hi float64) []Posting {
	if n == nil || len(n.entries) == 0 || lo > hi {
		return nil
	}
	start := sort.Search(len(n.entries), func(i int) bool {
		return n.entries[i].Val >= lo
	})
	if start >= len(n.entries) {
		return nil
	}
	var out []Posting
	for i := start; i < len(n.entries); i++ {
		e := n.entries[i]
		if e.Val > hi {
			break
		}
		out = append(out, Posting{Ordinal: e.Ordinal, ID: e.ID})
	}
	if len(out) <= 1 {
		return out
	}
	slices.SortFunc(out, func(a, b Posting) int {
		return a.Ordinal - b.Ordinal
	})
	dst := out[:1]
	for _, p := range out[1:] {
		if p.Ordinal != dst[len(dst)-1].Ordinal {
			dst = append(dst, p)
		}
	}
	return dst
}

type numericRangeCache struct {
	mu         sync.Mutex
	generation searchCacheGeneration
	fields     map[string]*NumericRangeIndex
}

// FieldNumericIndex builds or reuses a sorted numeric/date index for one field
// in the current search view. extract converts each raw doc value into (f64, ok).
func (idx *Index) FieldNumericIndex(field string, extract func(any) (float64, bool)) *NumericRangeIndex {
	if idx.DVGen&snapshotGenerationMask != 0 || (idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.numericRange
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	if cache.fields == nil || cache.generation != gen {
		cache.generation = gen
		cache.fields = make(map[string]*NumericRangeIndex)
	}
	if n, ok := cache.fields[field]; ok {
		return n
	}
	if len(cache.fields) >= 4 {
		clear(cache.fields)
	}
	entries := make([]NumericEntry, 0, len(idx.Order))
	for pos, id := range idx.Order {
		if _, live := idx.Docs[id]; !live {
			continue
		}
		if _, pending := idx.Pending[id]; pending {
			continue
		}
		var buf [1]any
		vals, _ := idx.DocValues[id].GetInto(field, &buf)
		for _, v := range vals {
			f, ok := extract(v)
			if !ok || math.IsNaN(f) {
				continue
			}
			entries = append(entries, NumericEntry{Val: f, Ordinal: pos, ID: id})
		}
	}
	slices.SortFunc(entries, func(a, b NumericEntry) int {
		if a.Val < b.Val {
			return -1
		}
		if a.Val > b.Val {
			return 1
		}
		return a.Ordinal - b.Ordinal
	})
	n := &NumericRangeIndex{entries: entries}
	cache.fields[field] = n
	return n
}
