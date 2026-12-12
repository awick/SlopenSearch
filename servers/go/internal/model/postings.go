package model

import "sync"

// Posting locates a document in the order used by a search view.
type Posting struct {
	ID      string
	Ordinal int
}

type postingsGeneration struct {
	values  uint64
	refresh uint64
	mapping int64
	seq     int64
}

type fieldPostingsCache struct {
	mu         sync.Mutex
	generation postingsGeneration
	fields     map[string]map[string][]Posting
}

// FieldPostings returns immutable postings for one field of the current view.
// The caller holds the index state lock and has entered the search view.
// A nil map asks the caller to scan, including for point-in-time snapshots and
// documents whose indexed values need rebuilding.
func (idx *Index) FieldPostings(field string, visit func([]any, func(string)) bool) map[string][]Posting {
	if idx.DVGen&snapshotGenerationMask != 0 || (idx.HasStale() && idx.DVGen&searchViewGenerationMask == 0) {
		return nil
	}
	cache := &idx.postings
	cache.mu.Lock()
	defer cache.mu.Unlock()
	gen := postingsGeneration{idx.DVGen, idx.refreshGen, idx.MappingVersion, idx.NextSeq}
	if cache.generation != gen || cache.fields == nil {
		cache.generation = gen
		cache.fields = make(map[string]map[string][]Posting)
	}
	if fieldMap, cached := cache.fields[field]; cached {
		return fieldMap
	}
	// Keep the working set bounded when searches move between many fields.
	if len(cache.fields) >= 8 {
		clear(cache.fields)
	}
	fieldMap := idx.buildPostings(field, visit)
	cache.fields[field] = fieldMap
	return fieldMap
}

func (idx *Index) buildPostings(field string, visit func([]any, func(string)) bool) map[string][]Posting {
	fieldMap := make(map[string][]Posting)
	for ordinal, id := range idx.Order {
		if _, live := idx.Docs[id]; !live {
			continue
		}
		values, indexed := idx.DocValues[id]
		if !indexed {
			return nil
		}
		if !visit(values[field], func(term string) {
			postings := fieldMap[term]
			if len(postings) == 0 || postings[len(postings)-1].Ordinal != ordinal {
				fieldMap[term] = append(postings, Posting{id, ordinal})
			}
		}) {
			return nil
		}
	}
	return fieldMap
}
