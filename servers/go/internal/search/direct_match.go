package search

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"slopensearch/internal/analysis"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// DirectMatch evaluates a top-level `match` query directly over cached
// TextFieldStats posting lists without per-document query dispatch, map
// lookups, binary searches, or doc-ID materialization for rejected hits.
type DirectMatch struct {
	Stats        *model.TextFieldStats
	Lists        [][]model.TextTermPosting
	IDFs         []float64 // precomputed idf * boost * mult per distinct term
	Mults        []int     // occurrences of each distinct term in query
	Required     int       // minimum matched term count (counting multiplicity)
	AllRequired  bool      // true when every distinct list must match (AND)
	K1OneMinusB  float64
	K1BOverAvgDL float64
	DocsOnly     bool
	Empty        bool
}

// PrepareDirectMatch returns a DirectMatch executor when `query` is a simple
// top-level `match` query on an indexed text field that can be scored directly
// from TextFieldStats. Returns (nil, false) to fall back to the general path.
func PrepareDirectMatch(idx *model.Index, query map[string]any) (*DirectMatch, bool) {
	if idx == nil || len(query) != 1 {
		return nil, false
	}
	raw, ok := query["match"]
	if !ok {
		return nil, false
	}
	body, ok := raw.(map[string]any)
	if !ok || len(body) != 1 {
		return nil, false
	}
	field, val, ok := singleEntry(body)
	if !ok || field == "" {
		return nil, false
	}
	info := buildFieldInfo(idx, field)
	if info.notIdx || info.typ == "match_only_text" {
		return nil, false
	}
	if info.typ != "" && info.typ != "text" && info.typ != "search_as_you_type" {
		return nil, false
	}

	var qtext string
	operator := "or"
	boost := 1.0
	var msm any
	hasMSM := false
	zeroAll := false

	switch v := val.(type) {
	case string:
		qtext = v
	case map[string]any:
		for k := range v {
			switch k {
			case "query", "operator", "boost", "minimum_should_match", "zero_terms_query":
			default:
				// fuzziness, analyzer, _name, prefix_length, max_expansions,
				// lenient, auto_generate_synonyms_phrase_query, etc. -> fallback
				return nil, false
			}
		}
		qv, hasQ := v["query"]
		if !hasQ {
			return nil, false
		}
		qs, ok := jsonv.ScalarString(qv)
		if !ok {
			return nil, false
		}
		qtext = qs
		if opRaw, hasOp := v["operator"]; hasOp {
			opStr, ok := opRaw.(string)
			if !ok {
				return nil, false
			}
			switch opStr {
			case "or", "OR":
				operator = "or"
			case "and", "AND":
				operator = "and"
			default:
				return nil, false
			}
		}
		if bRaw, hasB := v["boost"]; hasB {
			bf, ok := jsonv.ToFloat(bRaw)
			if !ok || math.IsNaN(bf) || bf < 0 {
				return nil, false
			}
			boost = bf
		}
		if mv, ok := v["minimum_should_match"]; ok {
			msm = mv
			hasMSM = true
		}
		if zt, ok := v["zero_terms_query"].(string); ok {
			if zt == "all" || zt == "ALL" {
				zeroAll = true
			} else if zt != "none" && zt != "NONE" {
				return nil, false
			}
		}
	default:
		qs, ok := jsonv.ScalarString(val)
		if !ok {
			return nil, false
		}
		qtext = qs
	}

	resolved := info.resolved
	searchAnalyzer := "standard"
	if info.def != nil {
		if a, ok := info.def["search_analyzer"].(string); ok && a != "" {
			searchAnalyzer = a
		} else if a, ok := info.def["analyzer"].(string); ok && a != "" {
			searchAnalyzer = a
		}
	}
	indexAnalyzer := "standard"
	if info.def != nil {
		if a, ok := info.def["analyzer"].(string); ok && a != "" {
			indexAnalyzer = a
		}
	}

	aidx := mapping.AnalysisIndex(idx)
	if hasCustomAnalysis(idx) {
		if _, hasSyn := analysis.SynonymAlternatives(aidx, searchAnalyzer, qtext); hasSyn {
			return nil, false
		}
	}
	toks := analysis.Tokens(aidx, searchAnalyzer, qtext)
	if len(toks) == 0 {
		if zeroAll {
			return nil, false
		}
		return &DirectMatch{Empty: true}, true
	}

	qtokens := make([]string, len(toks))
	for i, t := range toks {
		qtokens[i] = t.Term
	}

	required := 1
	if hasMSM {
		req, ok := directMatchMSM(msm, len(qtokens))
		if !ok {
			return nil, false
		}
		required = req
		if required <= 0 {
			required = 1
		}
	} else if operator == "and" {
		required = len(qtokens)
	}

	tfi := idx.TextFieldStats(resolved, textStatsVariant(idx, indexAnalyzer), func(vals []any, emit func(string)) bool {
		for _, v := range vals {
			s, _ := jsonv.ScalarString(v)
			for _, t := range analysis.Tokens(aidx, indexAnalyzer, s) {
				emit(t.Term)
			}
		}
		return true
	})
	if tfi == nil || tfi.N == 0 {
		return &DirectMatch{Empty: true}, true
	}

	// Deduplicate query tokens while preserving multiplicity.
	type termEntry struct {
		list []model.TextTermPosting
		idf  float64
		mult int
	}
	byTerm := make(map[string]int, len(qtokens))
	entries := make([]termEntry, 0, len(qtokens))
	nf := float64(tfi.N)
	allReq := required >= len(qtokens)
	maxPossible := 0
	for _, qt := range qtokens {
		if idxPos, seen := byTerm[qt]; seen {
			entries[idxPos].mult++
			if len(entries[idxPos].list) > 0 {
				maxPossible++
			}
			continue
		}
		list := tfi.Terms[qt]
		if len(list) == 0 {
			if allReq {
				return &DirectMatch{Empty: true}, true
			}
			byTerm[qt] = len(entries)
			entries = append(entries, termEntry{list: nil, idf: 0, mult: 1})
			continue
		}
		df := float64(len(list))
		idf := math.Log(1+(nf-df+0.5)/(df+0.5)) * boost
		byTerm[qt] = len(entries)
		entries = append(entries, termEntry{list: list, idf: idf, mult: 1})
		maxPossible++
	}
	if maxPossible < required {
		return &DirectMatch{Empty: true}, true
	}

	// Drop empty posting lists for OR queries.
	active := entries[:0]
	for _, e := range entries {
		if len(e.list) > 0 {
			active = append(active, e)
		}
	}
	if len(active) == 0 {
		return &DirectMatch{Empty: true}, true
	}

	// For AND queries, sort shortest posting list first to minimize work.
	if allReq && len(active) > 1 {
		sort.Slice(active, func(i, j int) bool {
			return len(active[i].list) < len(active[j].list)
		})
	}

	avgdl := tfi.SumDL / nf
	if avgdl == 0 {
		avgdl = 1
	}
	const k1 = 1.2
	bParam := 0.75
	if info.def != nil {
		if v, ok := info.def["norms"].(bool); ok && !v {
			bParam = 0
		}
	}
	docsOnly := false
	if info.def != nil {
		if io, _ := info.def["index_options"].(string); io == "docs" {
			docsOnly = true
		}
	}

	dm := &DirectMatch{
		Stats:        tfi,
		Lists:        make([][]model.TextTermPosting, len(active)),
		IDFs:         make([]float64, len(active)),
		Mults:        make([]int, len(active)),
		Required:     required,
		AllRequired:  allReq,
		K1OneMinusB:  k1 * (1 - bParam),
		K1BOverAvgDL: k1 * bParam / avgdl,
		DocsOnly:     docsOnly,
	}
	for i, e := range active {
		dm.Lists[i] = e.list
		dm.IDFs[i] = e.idf * float64(e.mult)
		dm.Mults[i] = e.mult
	}
	return dm, true
}

func directMatchMSM(raw any, total int) (int, bool) {
	switch v := raw.(type) {
	case int:
		if v < 0 {
			r := total + v
			if r < 1 {
				r = 1
			}
			return r, true
		}
		if v > total {
			return total, true
		}
		return v, true
	case int64:
		return directMatchMSM(int(v), total)
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return directMatchMSM(int(v), total)
	default:
		return 0, false
	}
}

type ordScoreEntry struct {
	ord   int32
	score float64
	pos   int
}

type ordScoreHeap []ordScoreEntry

func (h ordScoreHeap) init() {
	for i := len(h)/2 - 1; i >= 0; i-- {
		h.siftDown(i)
	}
}

func (h ordScoreHeap) siftDown(i int) {
	n := len(h)
	e := h[i]
	for {
		j1 := 2*i + 1
		if j1 >= n {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n {
			if h[j2].score < h[j1].score || (h[j2].score == h[j1].score && h[j2].pos > h[j1].pos) {
				j = j2
			}
		}
		if e.score < h[j].score || (e.score == h[j].score && e.pos > h[j].pos) {
			break
		}
		h[i] = h[j]
		i = j
	}
	h[i] = e
}

// EvalTopScores evaluates a DirectMatch and returns the top `limit` hits in
// descending score order plus total match count, using a pointer-free ordinal
// min-heap so doc IDs are only materialized for the final winners.
func (dm *DirectMatch) EvalTopScores(
	idx *model.Index,
	limit int,
	allLive bool,
	hasPending bool,
	hasMinScore bool,
	minScore float64,
) ([]MultiHit, int) {
	if dm.Empty {
		return nil, 0
	}
	heap := make(ordScoreHeap, 0, limit)
	total := 0
	minHeapScore := -math.MaxFloat64

	push := func(ord int32, sc float64) {
		if hasMinScore && !(sc >= minScore) {
			return
		}
		pos := total
		total++
		if limit == 0 {
			return
		}
		if len(heap) < limit {
			heap = append(heap, ordScoreEntry{ord: ord, score: sc, pos: pos})
			if len(heap) == limit {
				heap.init()
				minHeapScore = heap[0].score
			}
		} else if sc > minHeapScore {
			heap[0] = ordScoreEntry{ord: ord, score: sc, pos: pos}
			heap.siftDown(0)
			minHeapScore = heap[0].score
		}
	}

	// Ultra-fast specialized path for single-term match with allLive && !hasMinScore.
	if len(dm.Lists) == 1 && allLive && !hasMinScore {
		postings := dm.Lists[0]
		idf := dm.IDFs[0]
		docLen := dm.Stats.DocLen
		k1m := dm.K1OneMinusB
		k1b := dm.K1BOverAvgDL
		docsOnly := dm.DocsOnly
		nDocLen := len(docLen)
		for _, p := range postings {
			ord := p.Ord
			if int(ord) >= nDocLen {
				continue
			}
			dl := docLen[ord]
			if dl == 0 {
				continue
			}
			f := float64(p.TF)
			if docsOnly {
				f = 1
			}
			sc := idf * f / (f + k1m + k1b*float64(dl))
			pos := total
			total++
			if len(heap) < limit {
				heap = append(heap, ordScoreEntry{ord: ord, score: sc, pos: pos})
				if len(heap) == limit {
					heap.init()
					minHeapScore = heap[0].score
				}
			} else if sc > minHeapScore {
				heap[0] = ordScoreEntry{ord: ord, score: sc, pos: pos}
				heap.siftDown(0)
				minHeapScore = heap[0].score
			}
		}
	} else {
		dm.ForEachMatch(idx, allLive, hasPending, true, push)
	}

	if len(heap) == 0 {
		return nil, total
	}
	sort.Slice(heap, func(i, j int) bool {
		if heap[i].score != heap[j].score {
			return heap[i].score > heap[j].score
		}
		return heap[i].pos < heap[j].pos
	})
	order := idx.Order
	hits := make([]MultiHit, len(heap))
	for i, e := range heap {
		id := order[e.ord]
		hits[i] = MultiHit{
			Idx:        idx,
			Id:         id,
			Score:      e.score,
			DocOrdinal: int(e.ord) + 1,
		}
	}
	return hits, total
}

// ForEachMatch invokes fn(ord, score) for every matching live document in
// ascending ordinal order. When needScore is false, BM25 math is skipped.
func (dm *DirectMatch) ForEachMatch(
	idx *model.Index,
	allLive bool,
	hasPending bool,
	needScore bool,
	fn func(ord int32, score float64),
) {
	if dm.Empty {
		return
	}
	docLen := dm.Stats.DocLen
	nDocLen := len(docLen)
	k1m := dm.K1OneMinusB
	k1b := dm.K1BOverAvgDL
	docsOnly := dm.DocsOnly
	order := idx.Order

	isLive := func(ord int32) bool {
		if allLive {
			return true
		}
		if int(ord) >= len(order) {
			return false
		}
		id := order[ord]
		if _, live := idx.Docs[id]; !live {
			return false
		}
		if hasPending {
			if _, pending := idx.Pending[id]; pending {
				return false
			}
		}
		return true
	}

	// Single term
	if len(dm.Lists) == 1 {
		postings := dm.Lists[0]
		idf := dm.IDFs[0]
		for _, p := range postings {
			ord := p.Ord
			if int(ord) >= nDocLen || docLen[ord] == 0 {
				continue
			}
			if !isLive(ord) {
				continue
			}
			if !needScore {
				fn(ord, 0)
				continue
			}
			f := float64(p.TF)
			if docsOnly {
				f = 1
			}
			sc := idf * f / (f + k1m + k1b*float64(docLen[ord]))
			fn(ord, sc)
		}
		return
	}

	// Two-term AND (very common: match_and)
	if dm.AllRequired && len(dm.Lists) == 2 {
		l0, l1 := dm.Lists[0], dm.Lists[1]
		idf0, idf1 := dm.IDFs[0], dm.IDFs[1]
		n1 := len(l1)
		j := 0
		useGallop := n1 > len(l0)*8
		for _, p0 := range l0 {
			ord := p0.Ord
			if useGallop {
				// Exponential gallop then binary search
				step := 1
				for j+step < n1 && l1[j+step].Ord < ord {
					j += step
					step <<= 1
				}
				hi := j + step
				if hi > n1 {
					hi = n1
				}
				lo := j
				for lo < hi {
					mid := int(uint(lo+hi) >> 1)
					if l1[mid].Ord < ord {
						lo = mid + 1
					} else {
						hi = mid
					}
				}
				j = lo
			} else {
				for j < n1 && l1[j].Ord < ord {
					j++
				}
			}
			if j >= n1 {
				break
			}
			if l1[j].Ord != ord {
				continue
			}
			if int(ord) >= nDocLen || docLen[ord] == 0 {
				continue
			}
			if !isLive(ord) {
				continue
			}
			if !needScore {
				fn(ord, 0)
				continue
			}
			denom := k1m + k1b*float64(docLen[ord])
			f0 := float64(p0.TF)
			f1 := float64(l1[j].TF)
			if docsOnly {
				f0, f1 = 1, 1
			}
			sc := idf0*f0/(f0+denom) + idf1*f1/(f1+denom)
			fn(ord, sc)
		}
		return
	}

	// N-term AND (3+ terms)
	if dm.AllRequired {
		k := len(dm.Lists)
		l0 := dm.Lists[0]
		cursors := make([]int, k)
		for _, p0 := range l0 {
			ord := p0.Ord
			matched := true
			for i := 1; i < k; i++ {
				li := dm.Lists[i]
				c := cursors[i]
				for c < len(li) && li[c].Ord < ord {
					c++
				}
				cursors[i] = c
				if c >= len(li) {
					return
				}
				if li[c].Ord != ord {
					matched = false
					break
				}
			}
			if !matched || int(ord) >= nDocLen || docLen[ord] == 0 {
				continue
			}
			if !isLive(ord) {
				continue
			}
			if !needScore {
				fn(ord, 0)
				continue
			}
			denom := k1m + k1b*float64(docLen[ord])
			f0 := float64(p0.TF)
			if docsOnly {
				f0 = 1
			}
			sc := dm.IDFs[0] * f0 / (f0 + denom)
			for i := 1; i < k; i++ {
				fi := float64(dm.Lists[i][cursors[i]].TF)
				if docsOnly {
					fi = 1
				}
				sc += dm.IDFs[i] * fi / (fi + denom)
			}
			fn(ord, sc)
		}
		return
	}

	// General OR / minimum_should_match: k-way merge in ascending ordinal order.
	k := len(dm.Lists)
	cursors := make([]int, k)
	for {
		minOrd := int32(math.MaxInt32)
		for i := 0; i < k; i++ {
			if cursors[i] < len(dm.Lists[i]) {
				if o := dm.Lists[i][cursors[i]].Ord; o < minOrd {
					minOrd = o
				}
			}
		}
		if minOrd == math.MaxInt32 {
			break
		}
		matchedCount := 0
		sc := 0.0
		validDoc := int(minOrd) < nDocLen && docLen[minOrd] > 0
		var denom float64
		if validDoc && needScore {
			denom = k1m + k1b*float64(docLen[minOrd])
		}
		for i := 0; i < k; i++ {
			c := cursors[i]
			if c < len(dm.Lists[i]) && dm.Lists[i][c].Ord == minOrd {
				matchedCount += dm.Mults[i]
				if validDoc && needScore {
					fi := float64(dm.Lists[i][c].TF)
					if docsOnly {
						fi = 1
					}
					sc += dm.IDFs[i] * fi / (fi + denom)
				}
				cursors[i] = c + 1
			}
		}
		if matchedCount >= dm.Required && validDoc && isLive(minOrd) {
			fn(minOrd, sc)
		}
	}
}

// DirectMultiMatch evaluates a top-level `multi_match` query (`best_fields` or
// `most_fields`) directly over per-field DirectMatch posting scorers.
type DirectMultiMatch struct {
	Clauses    []*DirectMatch
	MostFields bool
	TieBreaker float64
	Boost      float64
}

// PrepareDirectMultiMatch returns a DirectMultiMatch executor for simple
// `best_fields` / `most_fields` multi_match queries over explicit text fields.
func PrepareDirectMultiMatch(idx *model.Index, query map[string]any) (*DirectMultiMatch, bool) {
	if idx == nil || len(query) != 1 {
		return nil, false
	}
	mm, ok := query["multi_match"].(map[string]any)
	if !ok || len(mm) == 0 {
		return nil, false
	}
	for k := range mm {
		switch k {
		case "query", "fields", "type", "operator", "minimum_should_match", "boost", "tie_breaker":
		default:
			return nil, false
		}
	}
	typ := "best_fields"
	if t, ok := mm["type"].(string); ok && t != "" {
		typ = t
	}
	if typ != "best_fields" && typ != "most_fields" {
		return nil, false
	}
	qv, hasQ := mm["query"]
	if !hasQ {
		return nil, false
	}
	qstr, ok := jsonv.ScalarString(qv)
	if !ok || qstr == "" {
		return nil, false
	}
	var fields []string
	switch fv := mm["fields"].(type) {
	case []any:
		for _, item := range fv {
			s, ok := item.(string)
			if !ok || s == "" || strings.Contains(s, "*") {
				return nil, false
			}
			fields = append(fields, s)
		}
	case string:
		if fv == "" || strings.Contains(fv, "*") {
			return nil, false
		}
		fields = []string{fv}
	default:
		return nil, false
	}
	if len(fields) == 0 {
		return nil, false
	}
	boost := 1.0
	if bRaw, hasB := mm["boost"]; hasB {
		bf, ok := jsonv.ToFloat(bRaw)
		if !ok || math.IsNaN(bf) || bf < 0 {
			return nil, false
		}
		boost = bf
	}
	tieBreaker := 0.0
	if tbRaw, hasTB := mm["tie_breaker"]; hasTB {
		tb, ok := jsonv.ToFloat(tbRaw)
		if !ok || math.IsNaN(tb) {
			return nil, false
		}
		tieBreaker = tb
	}
	clauses := make([]*DirectMatch, 0, len(fields))
	for _, f := range fields {
		name := f
		fboost := 1.0
		if caret := strings.IndexByte(f, '^'); caret >= 0 {
			name = f[:caret]
			bf, err := strconv.ParseFloat(f[caret+1:], 64)
			if err != nil || math.IsNaN(bf) || bf < 0 {
				return nil, false
			}
			fboost = bf
		}
		inner := map[string]any{
			"query": qstr,
			"boost": fboost,
		}
		if op, ok := mm["operator"]; ok {
			inner["operator"] = op
		}
		if msm, ok := mm["minimum_should_match"]; ok {
			inner["minimum_should_match"] = msm
		}
		dm, ok := PrepareDirectMatch(idx, map[string]any{
			"match": map[string]any{name: inner},
		})
		if !ok {
			return nil, false
		}
		clauses = append(clauses, dm)
	}
	return &DirectMultiMatch{
		Clauses:    clauses,
		MostFields: typ == "most_fields",
		TieBreaker: tieBreaker,
		Boost:      boost,
	}, true
}

// EvalTopScores scores all matching documents across clauses and returns top-K
// hits ordered by (score desc, ordinal asc) plus the exact total match count.
func (dmm *DirectMultiMatch) EvalTopScores(
	idx *model.Index, k int, allLive, hasPending, hasMinScore bool, minScore float64,
) ([]MultiHit, int) {
	type mmAccum struct {
		best float64
		sum  float64
	}
	// Estimate capacity from first non-empty clause.
	est := 0
	for _, c := range dmm.Clauses {
		for _, l := range c.Lists {
			if len(l) > est {
				est = len(l)
			}
		}
	}
	if est == 0 {
		return nil, 0
	}
	acc := make(map[int32]mmAccum, est)
	for _, c := range dmm.Clauses {
		if c.Empty {
			continue
		}
		c.ForEachMatch(idx, allLive, hasPending, true, func(ord int32, sc float64) {
			a := acc[ord]
			a.sum += sc
			if sc > a.best {
				a.best = sc
			}
			acc[ord] = a
		})
	}
	if len(acc) == 0 {
		return nil, 0
	}
	type scoredOrd struct {
		ord   int32
		score float64
	}
	heap := make([]scoredOrd, 0, min(k+1, len(acc)+1))
	less := func(a, b scoredOrd) bool {
		if a.score != b.score {
			return a.score < b.score
		}
		return a.ord > b.ord
	}
	siftUp := func(i int) {
		for i > 0 {
			p := (i - 1) / 2
			if !less(heap[i], heap[p]) {
				break
			}
			heap[i], heap[p] = heap[p], heap[i]
			i = p
		}
	}
	siftDown := func(i int) {
		n := len(heap)
		for {
			l := 2*i + 1
			if l >= n {
				break
			}
			best := l
			if r := l + 1; r < n && less(heap[r], heap[l]) {
				best = r
			}
			if !less(heap[best], heap[i]) {
				break
			}
			heap[i], heap[best] = heap[best], heap[i]
			i = best
		}
	}
	total := 0
	for ord, a := range acc {
		var sc float64
		if dmm.MostFields {
			sc = a.sum * dmm.Boost
		} else {
			sc = (a.best + dmm.TieBreaker*(a.sum-a.best)) * dmm.Boost
		}
		if hasMinScore && sc < minScore {
			continue
		}
		total++
		if k <= 0 {
			continue
		}
		cand := scoredOrd{ord: ord, score: sc}
		if len(heap) < k {
			heap = append(heap, cand)
			siftUp(len(heap) - 1)
		} else if less(heap[0], cand) {
			heap[0] = cand
			siftDown(0)
		}
	}
	sort.Slice(heap, func(i, j int) bool {
		if heap[i].score != heap[j].score {
			return heap[i].score > heap[j].score
		}
		return heap[i].ord < heap[j].ord
	})
	order := idx.Order
	hits := make([]MultiHit, len(heap))
	for i, h := range heap {
		hits[i] = MultiHit{
			Idx:        idx,
			Id:         order[h.ord],
			Score:      h.score,
			DocOrdinal: int(h.ord) + 1,
		}
	}
	return hits, total
}

// WarmTextPostings pre-builds cached TextFieldStats for top-level text fields
// of a recovered index using the parallel builder so the first query after a
// restart does not pay a cold-tokenization spike.
func WarmTextPostings(idx *model.Index) {
	if idx == nil || len(idx.Order) < 1000 {
		return
	}
	props, ok := idx.Mappings["properties"].(map[string]any)
	if !ok {
		return
	}
	aidx := mapping.AnalysisIndex(idx)
	for field, raw := range props {
		def, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		ft, _ := def["type"].(string)
		if ft != "text" {
			continue
		}
		if iv, ok := def["index"].(bool); ok && !iv {
			continue
		}
		analyzer := "standard"
		if a, ok := def["analyzer"].(string); ok && a != "" {
			analyzer = a
		}
		idx.TextFieldStats(field, textStatsVariant(idx, analyzer), func(vals []any, emit func(string)) bool {
			for _, v := range vals {
				s, _ := jsonv.ScalarString(v)
				for _, t := range analysis.Tokens(aidx, analyzer, s) {
					emit(t.Term)
				}
			}
			return true
		})
	}
}
