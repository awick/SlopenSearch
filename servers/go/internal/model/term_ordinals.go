package model

import "sync"

const termOrdinalFallback = ^uint32(0)

// TermOrdinalColumn is a per-view dictionary of single-valued bucket keys.
// The missing term has ordinal zero. Multi-valued rows use the regular reader.
type TermOrdinalColumn struct {
	ordinals []uint32
	terms    []string
}

func (c *TermOrdinalColumn) Ordinal(pos int) (uint32, bool) {
	if pos < 0 || pos >= len(c.ordinals) || c.ordinals[pos] == termOrdinalFallback {
		return 0, false
	}
	return c.ordinals[pos], true
}

func (c *TermOrdinalColumn) NumTerms() int { return len(c.terms) }

func (c *TermOrdinalColumn) Term(ordinal uint32) string { return c.terms[ordinal] }

type termOrdinalCache struct {
	mu         sync.Mutex
	generation searchCacheGeneration
	fields     map[postingsKey]*TermOrdinalColumn
}

// TermOrdinals uses the same visibility and invalidation rules as postings.
func (idx *Index) TermOrdinals(field, variant string, read func(map[string]any, map[string][]any) (string, bool, bool)) *TermOrdinalColumn {
	if len(idx.Order) > 2_000_000 || idx.DVGen&snapshotGenerationMask != 0 ||
		(idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.termOrdinals
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := idx.searchCacheGeneration()
	if cache.fields == nil || cache.generation != gen {
		cache.generation = gen
		cache.fields = make(map[postingsKey]*TermOrdinalColumn)
	}
	key := postingsKey{field, variant}
	if column, found := cache.fields[key]; found {
		return column
	}
	if len(cache.fields) == 2 {
		clear(cache.fields)
	}
	column := &TermOrdinalColumn{ordinals: make([]uint32, len(idx.Order)), terms: []string{""}}
	lookup := make(map[string]uint32)
	for i, id := range idx.Order {
		doc, live := idx.Docs[id]
		if !live {
			continue
		}
		value, present, single := read(doc, idx.DocValues[id])
		if !single {
			column.ordinals[i] = termOrdinalFallback
			continue
		}
		if !present {
			continue
		}
		ordinal, found := lookup[value]
		if !found {
			if len(column.terms) > 1<<18 {
				cache.fields[key] = nil
				return nil
			}
			ordinal = uint32(len(column.terms))
			lookup[value] = ordinal
			column.terms = append(column.terms, value)
		}
		column.ordinals[i] = ordinal
	}
	cache.fields[key] = column
	return column
}
