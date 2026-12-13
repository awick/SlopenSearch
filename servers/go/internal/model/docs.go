package model

import "slopensearch/internal/jsonv"

// Document state of an index: sequence numbers, versions, routing and the
// unrefreshed (pending) writes.

// DocSource returns the parsed _source map for document id, decoding it on
// demand from CompactDocs when Docs[id] is nil. Returns (nil, false) if id
// does not exist in the index.
func (idx *Index) DocSource(id string) (map[string]any, bool) {
	doc, live := idx.Docs[id]
	if !live {
		return nil, false
	}
	if doc != nil {
		return doc, true
	}
	if raw := idx.CompactDocs[id]; len(raw) > 0 {
		var m map[string]any
		if err := jsonv.Unmarshal(raw, &m); err == nil && m != nil {
			return m, true
		}
	}
	return map[string]any{}, true
}

// SetDoc stores a parsed _source map for id and clears any compact representation.
func (idx *Index) SetDoc(id string, doc map[string]any) {
	idx.Docs[id] = doc
	if len(idx.CompactDocs) > 0 {
		delete(idx.CompactDocs, id)
	}
}

// SetCompactDoc stores compact JSON _source bytes for id while setting
// Docs[id] = nil so existence checks and len(Docs) stay exact without retaining
// the parsed map[string]any tree in memory.
func (idx *Index) SetCompactDoc(id string, raw []byte) {
	if idx.CompactDocs == nil {
		idx.CompactDocs = map[string][]byte{}
	}
	idx.Docs[id] = nil
	idx.CompactDocs[id] = raw
}

// DeleteDoc removes id from both Docs and CompactDocs.
func (idx *Index) DeleteDoc(id string) {
	delete(idx.Docs, id)
	if len(idx.CompactDocs) > 0 {
		delete(idx.CompactDocs, id)
	}
}

// AllocSeqNo returns the next sequence number of the index.
func (idx *Index) AllocSeqNo() int64 {
	idx.EnsureDocState()
	n := idx.NextSeq
	idx.NextSeq++
	return n
}

// CurrentVersion is the _version of a document (0 if it does not exist).
func (idx *Index) CurrentVersion(id string) int64 {
	idx.EnsureDocState()
	if v, ok := idx.Versions[id]; ok {
		return v
	}
	if _, ok := idx.Docs[id]; ok {
		return 1
	}
	return 0
}

// SetVersion records a document's _version, omitting the default version 1 for
// live documents so idx.Versions stays empty during initial bulk loads.
func (idx *Index) SetVersion(id string, ver int64, live bool) {
	if ver == 1 && live {
		if len(idx.Versions) > 0 {
			delete(idx.Versions, id)
		}
		return
	}
	idx.EnsureDocState()
	idx.Versions[id] = ver
}

// PrimaryTerm returns the document's _primary_term (1 by default when present).
func (idx *Index) PrimaryTerm(id string) int64 {
	if idx.PrimaryTerms != nil {
		if t, ok := idx.PrimaryTerms[id]; ok {
			return t
		}
	}
	if _, ok := idx.Docs[id]; ok {
		return 1
	}
	if _, ok := idx.SeqNos[id]; ok {
		return 1
	}
	return 0
}

// SetPrimaryTerm records a document's _primary_term, omitting the default term
// 1 so idx.PrimaryTerms stays empty on single-node indices.
func (idx *Index) SetPrimaryTerm(id string, term int64) {
	if term == 1 {
		if len(idx.PrimaryTerms) > 0 {
			delete(idx.PrimaryTerms, id)
		}
		return
	}
	idx.EnsureDocState()
	idx.PrimaryTerms[id] = term
}

// RoutingRequired reports _routing.required in the mappings.
func (idx *Index) RoutingRequired() bool {
	m, _ := idx.Mappings["_routing"].(map[string]any)
	if m == nil {
		return false
	}
	b, _ := m["required"].(bool)
	return b
}

// SourceEnabled reports _source.enabled in the mappings (default true).
func (idx *Index) SourceEnabled() bool {
	m, _ := idx.Mappings["_source"].(map[string]any)
	if m == nil {
		return true
	}
	if b, ok := m["enabled"].(bool); ok {
		return b
	}
	return true
}

// RoutingMatches reports whether a request for document id with routing
// addresses the shard that holds it.
func (idx *Index) RoutingMatches(id, routing string) bool {
	if idx.NumShards() <= 1 {
		return true
	}
	return idx.ShardFor(id, routing) == idx.DocShard(id)
}

// MarkPending records an unrefreshed write. Searches keep seeing the version
// NoteWrite recorded for a document they could already see; without one the
// new version stays visible (a document never disappears from searches).
func (idx *Index) MarkPending(id string, doc map[string]any, existed bool) {
	if _, pending := idx.Pending[id]; existed && !pending {
		if st := idx.Stale[id]; st == nil || st.gen != idx.refreshGen {
			return
		}
	}
	idx.Pending[id] = nil
}
