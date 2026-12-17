package search

import (
	"iter"
	"math"
	"math/bits"
	"slices"
	"strings"

	"slopensearch/internal/analysis"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

type candidateSet struct {
	ordinals []int32
	postings []model.Posting
	ok       bool
}

// CandidateDocs iterates the search view in document order. Supported queries
// use postings to narrow candidates before ordinary filtering and scoring.
func CandidateDocs(idx *model.Index, query map[string]any) iter.Seq2[int, string] {
	res := resolveCandidates(idx, query)
	if !res.ok {
		return slices.All(idx.Order)
	}
	if res.postings != nil {
		return func(yield func(int, string) bool) {
			for _, posting := range res.postings {
				if !yield(posting.Ordinal, posting.ID) {
					return
				}
			}
		}
	}
	order := idx.Order
	return func(yield func(int, string) bool) {
		for _, ord := range res.ordinals {
			if !yield(int(ord), order[ord]) {
				return
			}
		}
	}
}

func resolveCandidates(idx *model.Index, query map[string]any) candidateSet {
	if ords, ok := keywordCandidates(idx, query); ok {
		return candidateSet{ordinals: ords, ok: true}
	}
	if ords, ok := textMatchCandidates(idx, query); ok {
		return candidateSet{ordinals: ords, ok: true}
	}
	if ords, ok := multiMatchCandidates(idx, query); ok {
		return candidateSet{ordinals: ords, ok: true}
	}
	if ords, ok := phraseCandidates(idx, query); ok {
		return candidateSet{ordinals: ords, ok: true}
	}
	if postings, ok := rangeCandidates(idx, query); ok {
		return candidateSet{postings: postings, ok: true}
	}
	if postings, ok := geoCandidates(idx, query); ok {
		return candidateSet{postings: postings, ok: true}
	}
	if res := boolCandidates(idx, query); res.ok {
		return res
	}
	return candidateSet{}
}

func keywordCandidates(idx *model.Index, query map[string]any) ([]int32, bool) {
	clause, ok := parseKeywordClause(idx, query, false)
	if !ok {
		return nil, false
	}
	return clause.candidates(idx)
}

// ExactKeywordPostings returns exact matching document ordinals and constant
// score for a simple keyword term/terms query (or a bool query composed solely
// of simple keyword must/filter/must_not clauses) whose postings already
// guarantee the match without per-document re-evaluation.
func ExactKeywordPostings(idx *model.Index, query map[string]any) ([]int32, float64, bool) {
	if clause, boost, ok := parseExactKeywordClause(idx, query, false); ok {
		ords, ok := clause.candidates(idx)
		if !ok {
			return nil, 0, false
		}
		return ords, boost, true
	}
	return exactBoolKeywordPostings(idx, query)
}

func parseExactKeywordClause(idx *model.Index, query map[string]any, allowMatch bool) (keywordClause, float64, bool) {
	if len(query) != 1 {
		return keywordClause{}, 0, false
	}
	boost := 1.0
	if body, ok := query["term"].(map[string]any); ok {
		for _, raw := range body {
			if spec, wrapped := raw.(map[string]any); wrapped {
				if spec["_name"] != nil {
					return keywordClause{}, 0, false
				}
				if bRaw, has := spec["boost"]; has {
					b, ok := jsonv.ToFloat(bRaw)
					if !ok {
						return keywordClause{}, 0, false
					}
					boost = b
				}
			}
		}
	} else if body, ok := query["terms"].(map[string]any); ok {
		if body["_name"] != nil {
			return keywordClause{}, 0, false
		}
		if bRaw, has := body["boost"]; has {
			b, ok := jsonv.ToFloat(bRaw)
			if !ok {
				return keywordClause{}, 0, false
			}
			boost = b
		}
	} else if body, ok := query["match"].(map[string]any); ok && allowMatch && len(body) == 1 {
		for _, raw := range body {
			if _, ok := raw.(string); !ok {
				return keywordClause{}, 0, false
			}
		}
	}
	clause, ok := parseKeywordClause(idx, query, allowMatch)
	if !ok {
		return keywordClause{}, 0, false
	}
	return clause, boost, true
}

func exactBoolKeywordPostings(idx *model.Index, query map[string]any) ([]int32, float64, bool) {
	if idx == nil || len(query) != 1 {
		return nil, 0, false
	}
	bm, ok := query["bool"].(map[string]any)
	if !ok || len(bm) == 0 {
		return nil, 0, false
	}
	boolBoost := 1.0
	for k, v := range bm {
		switch k {
		case "must", "filter", "must_not":
		case "boost":
			b, ok := jsonv.ToFloat(v)
			if !ok {
				return nil, 0, false
			}
			boolBoost = b
		default:
			return nil, 0, false
		}
	}
	var smallPos []keywordClause
	var largePos []keywordClause
	var negs []keywordClause
	mustScore := 0.0
	hasPos := false

	addPos := func(list []any, isMust bool) bool {
		for _, raw := range list {
			cm, ok := raw.(map[string]any)
			if !ok {
				return false
			}
			cl, boost, ok := parseExactKeywordClause(idx, cm, true)
			if !ok {
				return false
			}
			hasPos = true
			if isMust {
				mustScore += boost
			}
			if len(cl.terms) > 32 {
				largePos = append(largePos, cl)
			} else {
				smallPos = append(smallPos, cl)
			}
		}
		return true
	}
	if !addPos(AsQueryList(bm["must"]), true) {
		return nil, 0, false
	}
	if !addPos(AsQueryList(bm["filter"]), false) {
		return nil, 0, false
	}
	for _, raw := range AsQueryList(bm["must_not"]) {
		cm, ok := raw.(map[string]any)
		if !ok {
			return nil, 0, false
		}
		cl, _, ok := parseExactKeywordClause(idx, cm, true)
		if !ok {
			return nil, 0, false
		}
		negs = append(negs, cl)
	}
	if !hasPos {
		return nil, 0, false
	}

	var base []int32
	if len(smallPos) > 0 {
		lists := make([][]int32, 0, len(smallPos))
		for _, cl := range smallPos {
			ords, ok := cl.candidates(idx)
			if !ok {
				return nil, 0, false
			}
			if len(ords) == 0 {
				return nil, mustScore * boolBoost, true
			}
			lists = append(lists, ords)
		}
		base = intersectOrdinalLists(lists)
		if len(base) == 0 {
			return nil, mustScore * boolBoost, true
		}
	} else {
		ords, ok := largePos[0].candidates(idx)
		if !ok {
			return nil, 0, false
		}
		if len(ords) == 0 {
			return nil, mustScore * boolBoost, true
		}
		base = ords
		largePos = largePos[1:]
	}

	for _, cl := range largePos {
		bits, ok := cl.bitmap(idx)
		if !ok {
			return nil, 0, false
		}
		filtered := make([]int32, 0, min(len(base), 256))
		for _, ord := range base {
			if int(uint(ord)>>6) < len(bits) && bits[uint(ord)>>6]&(1<<(uint(ord)&63)) != 0 {
				filtered = append(filtered, ord)
			}
		}
		base = filtered
		if len(base) == 0 {
			return nil, mustScore * boolBoost, true
		}
	}
	for _, cl := range negs {
		bits, ok := cl.bitmap(idx)
		if !ok {
			return nil, 0, false
		}
		filtered := make([]int32, 0, len(base))
		for _, ord := range base {
			if int(uint(ord)>>6) >= len(bits) || bits[uint(ord)>>6]&(1<<(uint(ord)&63)) == 0 {
				filtered = append(filtered, ord)
			}
		}
		base = filtered
		if len(base) == 0 {
			return nil, mustScore * boolBoost, true
		}
	}
	return base, mustScore * boolBoost, true
}

type keywordClause struct {
	field string
	terms []string
}

func parseKeywordClause(idx *model.Index, query map[string]any, allowMatch bool) (keywordClause, bool) {
	if len(query) != 1 {
		return keywordClause{}, false
	}
	field, terms, ok := inlineKeywordTerms(idx, query)
	match := false
	if body := asMap(query["match"]); !ok && allowMatch && len(body) == 1 {
		f, raw, _ := singleEntry(body)
		if value, simple := raw.(string); simple {
			field, terms, ok, match = f, []string{value}, true, true
		}
	}
	if !ok || field == "" || strings.HasPrefix(field, "_") || strings.Contains(field, "#") {
		return keywordClause{}, false
	}
	def, _ := mapping.FieldDef(idx, field)
	if def["type"] != "keyword" || (def["index"] == false && def["doc_values"] == false) {
		return keywordClause{}, false
	}
	if match && def["split_queries_on_whitespace"] == true {
		return keywordClause{}, false
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return keywordClause{}, false
	}
	return keywordClause{field, terms}, true
}

func fieldHasNormalizer(idx *model.Index, field string) bool {
	def, ok := mapping.FieldDef(idx, field)
	if !ok {
		return false
	}
	norm, _ := def["normalizer"].(string)
	return norm != ""
}

func (clause keywordClause) fieldPostings(idx *model.Index) map[string][]int32 {
	return idx.FieldPostings(clause.field, "keyword", func(values []any, add func(string)) bool {
		for _, value := range values {
			s, ok := value.(string)
			if !ok {
				return false
			}
			add(s)
		}
		return true
	})
}

func (clause keywordClause) candidates(idx *model.Index) ([]int32, bool) {
	postings := clause.fieldPostings(idx)
	if postings == nil {
		return nil, false
	}
	if fieldHasNormalizer(idx, clause.field) {
		for i, term := range clause.terms {
			clause.terms[i] = mapping.NormalizeQueryValue(idx, clause.field, term)
		}
	}
	return unionOrdinals(postings, clause.terms, len(idx.Order)), true
}

func (clause keywordClause) bitmap(idx *model.Index) ([]uint64, bool) {
	postings := clause.fieldPostings(idx)
	if postings == nil {
		return nil, false
	}
	orderLen := len(idx.Order)
	if orderLen == 0 {
		return nil, true
	}
	words := make([]uint64, (orderLen+63)/64)
	if fieldHasNormalizer(idx, clause.field) {
		for _, term := range clause.terms {
			norm := mapping.NormalizeQueryValue(idx, clause.field, term)
			for _, ord := range postings[norm] {
				words[uint(ord)>>6] |= 1 << (uint(ord) & 63)
			}
		}
	} else {
		for _, term := range clause.terms {
			for _, ord := range postings[term] {
				words[uint(ord)>>6] |= 1 << (uint(ord) & 63)
			}
		}
	}
	return words, true
}

type textMatchClause struct {
	field     string
	terms     []string
	allTerms  bool
	empty     bool
}

func parseTextMatchClause(idx *model.Index, query map[string]any) (textMatchClause, bool) {
	if len(query) != 1 {
		return textMatchClause{}, false
	}
	body, ok := query["match"].(map[string]any)
	if !ok || len(body) != 1 {
		return textMatchClause{}, false
	}
	field, raw, _ := singleEntry(body)
	if field == "" || field == "_id" || strings.HasPrefix(field, "_") || strings.Contains(field, "#") {
		return textMatchClause{}, false
	}
	if _, isArr := raw.([]any); isArr || raw == nil {
		return textMatchClause{}, false
	}
	text, opts := QueryText(raw)
	m, isMap := opts.(map[string]any)
	if isMap {
		if _, has := m["query"]; !has {
			return textMatchClause{}, false
		}
		for k := range m {
			switch k {
			case "query", "operator", "analyzer", "minimum_should_match", "fuzziness",
				"fuzzy_transpositions", "prefix_length", "max_expansions", "lenient",
				"zero_terms_query", "boost", "auto_generate_synonyms_phrase_query",
				"fuzzy_rewrite", "cutoff_frequency", "_name":
			default:
				return textMatchClause{}, false
			}
		}
		if _, has := m["fuzziness"]; has {
			return textMatchClause{}, false
		}
		if a, ok := m["analyzer"].(string); ok && a != "" {
			return textMatchClause{}, false
		}
	} else if _, rawIsMap := raw.(map[string]any); rawIsMap {
		return textMatchClause{}, false
	}
	operator := "or"
	zeroTermsAll := false
	if m != nil {
		if o, ok := m["operator"].(string); ok {
			u := strings.ToUpper(o)
			if u != "AND" && u != "OR" {
				return textMatchClause{}, false
			}
			operator = strings.ToLower(u)
		}
		if z, ok := m["zero_terms_query"].(string); ok {
			u := strings.ToUpper(z)
			if u != "NONE" && u != "ALL" {
				return textMatchClause{}, false
			}
			zeroTermsAll = u == "ALL"
		}
	}
	def, _ := mapping.FieldDef(idx, field)
	ftype, _ := def["type"].(string)
	if (ftype != "text" && ftype != "match_only_text" && ftype != "search_as_you_type") || def["index"] == false {
		return textMatchClause{}, false
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return textMatchClause{}, false
	}
	c := QueryCtx{Idx: idx}
	analyzer := c.analyzerName(field, opts)
	if _, matched := analysis.SynonymAlternatives(mapping.AnalysisIndex(idx), analyzer, text); matched {
		return textMatchClause{}, false
	}
	qtokens := c.analyzeField(field, opts, text)
	if len(qtokens) == 0 {
		if zeroTermsAll {
			return textMatchClause{}, false
		}
		return textMatchClause{field: field, empty: true}, true
	}
	required := 1
	if m != nil {
		req, merr := msmRequired(m["minimum_should_match"], len(qtokens), operator == "and")
		if merr != nil {
			return textMatchClause{}, false
		}
		required = req
		if len(qtokens) == 1 {
			required = 1
		}
	} else if operator == "and" {
		required = len(qtokens)
	}
	return textMatchClause{
		field:    field,
		terms:    qtokens,
		allTerms: required >= len(qtokens),
	}, true
}

func (clause textMatchClause) candidates(idx *model.Index) ([]int32, bool) {
	if clause.empty {
		return nil, true
	}
	postings := textPostings(idx, clause.field)
	if postings == nil {
		return nil, false
	}
	if clause.allTerms && len(clause.terms) > 1 {
		return intersectPostingsTerms(postings, clause.terms), true
	}
	return unionOrdinals(postings, clause.terms, len(idx.Order)), true
}

func textMatchCandidates(idx *model.Index, query map[string]any) ([]int32, bool) {
	clause, ok := parseTextMatchClause(idx, query)
	if !ok {
		return nil, false
	}
	return clause.candidates(idx)
}

type multiMatchClause struct {
	fields []string
	text   string
	empty  bool
}

func parseMultiMatchClause(idx *model.Index, query map[string]any) (multiMatchClause, bool) {
	if len(query) != 1 {
		return multiMatchClause{}, false
	}
	bm, ok := query["multi_match"].(map[string]any)
	if !ok {
		return multiMatchClause{}, false
	}
	text, _ := jsonv.ToString(bm["query"])
	if text == "" {
		return multiMatchClause{}, false
	}
	typ, _ := bm["type"].(string)
	switch typ {
	case "", "best_fields", "most_fields", "cross_fields":
	default:
		return multiMatchClause{}, false
	}
	if _, has := bm["fuzziness"]; has {
		return multiMatchClause{}, false
	}
	if a, ok := bm["analyzer"].(string); ok && a != "" {
		return multiMatchClause{}, false
	}
	if o, ok := bm["operator"].(string); ok {
		u := strings.ToUpper(o)
		if u != "AND" && u != "OR" {
			return multiMatchClause{}, false
		}
	}
	if z, ok := bm["zero_terms_query"].(string); ok {
		u := strings.ToUpper(z)
		if u != "NONE" {
			return multiMatchClause{}, false
		}
	}
	var rawFields []string
	switch t := bm["fields"].(type) {
	case []any:
		for _, e := range t {
			if s, ok := jsonv.ToString(e); ok {
				rawFields = append(rawFields, s)
			}
		}
	case string:
		rawFields = []string{t}
	}
	if len(rawFields) == 0 {
		return multiMatchClause{}, false
	}
	c := QueryCtx{Idx: idx}
	fields := make([]string, 0, len(rawFields))
	anyTokens := false
	for _, f := range rawFields {
		name, _ := stripFieldBoost(f)
		if name == "" || strings.HasPrefix(name, "_") || strings.ContainsAny(name, "*?#") {
			return multiMatchClause{}, false
		}
		if _, nested := nestedAncestorPath(idx, name); nested {
			return multiMatchClause{}, false
		}
		def, _ := mapping.FieldDef(idx, name)
		ftype, _ := def["type"].(string)
		if (ftype != "text" && ftype != "match_only_text" && ftype != "search_as_you_type") || def["index"] == false {
			return multiMatchClause{}, false
		}
		analyzer := c.analyzerName(name, nil)
		if _, matched := analysis.SynonymAlternatives(mapping.AnalysisIndex(idx), analyzer, text); matched {
			return multiMatchClause{}, false
		}
		qtokens := c.analyzeField(name, nil, text)
		if msm, has := bm["minimum_should_match"]; has && len(qtokens) > 0 {
			if _, merr := msmRequired(msm, len(qtokens), false); merr != nil {
				return multiMatchClause{}, false
			}
		}
		if len(qtokens) > 0 {
			anyTokens = true
		}
		fields = append(fields, name)
	}
	if !anyTokens {
		return multiMatchClause{empty: true}, true
	}
	return multiMatchClause{fields: fields, text: text}, true
}

func (clause multiMatchClause) candidates(idx *model.Index) ([]int32, bool) {
	if clause.empty {
		return nil, true
	}
	c := QueryCtx{Idx: idx}
	var lists [][]int32
	for _, field := range clause.fields {
		qtokens := c.analyzeField(field, nil, clause.text)
		if len(qtokens) == 0 {
			continue
		}
		postings := textPostings(idx, field)
		if postings == nil {
			return nil, false
		}
		for _, qt := range qtokens {
			if list := postings[qt]; len(list) > 0 {
				lists = append(lists, list)
			}
		}
	}
	return unionOrdinalLists(lists, len(idx.Order)), true
}

func multiMatchCandidates(idx *model.Index, query map[string]any) ([]int32, bool) {
	clause, ok := parseMultiMatchClause(idx, query)
	if !ok {
		return nil, false
	}
	return clause.candidates(idx)
}

type ordinalClauseFn func(*model.Index) ([]int32, bool)
type postingClauseFn func(*model.Index) ([]model.Posting, bool)

func classifyBoolClause(idx *model.Index, q map[string]any) (ordinalClauseFn, postingClauseFn, bool) {
	if all, ok := q["match_all"].(map[string]any); len(q) == 1 && ok && all != nil {
		return nil, nil, true
	}
	if clause, ok := parseKeywordClause(idx, q, true); ok {
		return clause.candidates, nil, true
	}
	if clause, ok := parseTextMatchClause(idx, q); ok {
		return clause.candidates, nil, true
	}
	if clause, ok := parseMultiMatchClause(idx, q); ok {
		return clause.candidates, nil, true
	}
	if clause, ok := parsePhraseClause(idx, q); ok {
		return clause.candidates, nil, true
	}
	if _, ok := q["range"]; ok {
		if fn, safe := parseRangeClause(idx, q); safe {
			return nil, fn, true
		}
	}
	if _, ok := q["geo_distance"]; ok {
		if fn, safe := parseGeoClause(idx, q); safe {
			return nil, fn, true
		}
	}
	if _, ok := q["geo_bounding_box"]; ok {
		if fn, safe := parseGeoClause(idx, q); safe {
			return nil, fn, true
		}
	}
	return nil, nil, false
}

func boolCandidates(idx *model.Index, query map[string]any) candidateSet {
	body, _ := query["bool"].(map[string]any)
	if len(query) != 1 || len(body) == 0 {
		return candidateSet{}
	}
	for key := range body {
		switch key {
		case "must", "filter", "should", "must_not", "minimum_should_match", "boost", "adjust_pure_negative", "_name":
		default:
			return candidateSet{}
		}
	}
	var fastClauses []ordinalClauseFn
	var scanClauses []postingClauseFn
	for _, key := range []string{"must", "filter", "should", "must_not"} {
		for _, raw := range AsQueryList(body[key]) {
			q, _ := raw.(map[string]any)
			fastFn, scanFn, safe := classifyBoolClause(idx, q)
			if !safe {
				// Keep evaluator errors visible for clauses that may fail during
				// evaluation, including clauses that aren't used for selection.
				return candidateSet{}
			}
			if key == "must" || key == "filter" {
				if fastFn != nil {
					fastClauses = append(fastClauses, fastFn)
				} else if scanFn != nil {
					scanClauses = append(scanClauses, scanFn)
				}
			}
		}
	}
	if len(fastClauses) > 0 {
		lists := make([][]int32, 0, len(fastClauses))
		for _, fn := range fastClauses {
			ords, ok := fn(idx)
			if !ok {
				continue
			}
			if len(ords) == 0 {
				return candidateSet{ordinals: nil, ok: true}
			}
			lists = append(lists, ords)
		}
		if len(lists) > 0 {
			return candidateSet{ordinals: intersectOrdinalLists(lists), ok: true}
		}
	}
	if len(scanClauses) > 0 {
		var best []model.Posting
		indexed := false
		for _, fn := range scanClauses {
			if postings, ok := fn(idx); ok && (!indexed || len(postings) < len(best)) {
				best, indexed = postings, true
				if len(best) == 0 {
					break
				}
			}
		}
		if indexed {
			return candidateSet{postings: best, ok: true}
		}
	}
	return candidateSet{}
}

func unionOrdinals(postings map[string][]int32, terms []string, orderLen int) []int32 {
	if len(terms) == 1 {
		return postings[terms[0]]
	}
	if len(terms) > 32 && orderLen > 0 {
		words := make([]uint64, (orderLen+63)/64)
		for _, term := range terms {
			for _, ord := range postings[term] {
				words[uint(ord)>>6] |= 1 << (uint(ord) & 63)
			}
		}
		count := 0
		for _, w := range words {
			count += bits.OnesCount64(w)
		}
		if count == 0 {
			return nil
		}
		candidates := make([]int32, 0, count)
		for i, w := range words {
			base := int32(i << 6)
			for w != 0 {
				candidates = append(candidates, base+int32(bits.TrailingZeros64(w)))
				w &= w - 1
			}
		}
		return candidates
	}
	seenTerms := make(map[string]struct{}, len(terms))
	lists := make([][]int32, 0, len(terms))
	for _, term := range terms {
		list := postings[term]
		_, seen := seenTerms[term]
		if seen || len(list) == 0 {
			continue
		}
		seenTerms[term] = struct{}{}
		lists = append(lists, list)
	}
	return unionOrdinalLists(lists, orderLen)
}

func unionOrdinalLists(lists [][]int32, orderLen int) []int32 {
	switch len(lists) {
	case 0:
		return nil
	case 1:
		return lists[0]
	}
	first, last, entries := int32(orderLen), int32(0), 0
	for _, list := range lists {
		if len(list) == 0 {
			continue
		}
		if list[0] < first {
			first = list[0]
		}
		if list[len(list)-1] > last {
			last = list[len(list)-1]
		}
		entries += len(list)
	}
	if entries == 0 {
		return nil
	}
	// A bitmap emits dense unions in document order without a hash table
	// of ordinals or a sort. Sparse unions avoid scanning a large empty span.
	if int(last-first)/32 <= entries {
		return denseOrdinalUnion(lists, first, last)
	}
	seen := make(map[int32]struct{}, entries)
	candidates := make([]int32, 0, entries)
	for _, list := range lists {
		for _, ord := range list {
			if _, ok := seen[ord]; !ok {
				seen[ord] = struct{}{}
				candidates = append(candidates, ord)
			}
		}
	}
	slices.Sort(candidates)
	return candidates
}

func denseOrdinalUnion(lists [][]int32, first, last int32) []int32 {
	words := make([]uint64, int(last-first)/64+1)
	for _, list := range lists {
		for _, ord := range list {
			offset := int(ord - first)
			words[offset/64] |= 1 << (offset % 64)
		}
	}
	count := 0
	for _, word := range words {
		count += bits.OnesCount64(word)
	}
	candidates := make([]int32, 0, count)
	for i, word := range words {
		for word != 0 {
			ordinal := first + int32(64*i+bits.TrailingZeros64(word))
			candidates = append(candidates, ordinal)
			word &= word - 1
		}
	}
	return candidates
}

func intersectPostingsTerms(postings map[string][]int32, terms []string) []int32 {
	seen := make(map[string]struct{}, len(terms))
	lists := make([][]int32, 0, len(terms))
	for _, term := range terms {
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		list := postings[term]
		if len(list) == 0 {
			return nil
		}
		lists = append(lists, list)
	}
	return intersectOrdinalLists(lists)
}

func intersectOrdinalLists(lists [][]int32) []int32 {
	if len(lists) == 0 {
		return nil
	}
	if len(lists) == 1 {
		return lists[0]
	}
	slices.SortFunc(lists, func(a, b []int32) int { return len(a) - len(b) })
	cur := lists[0]
	for _, next := range lists[1:] {
		cur = intersectTwoOrdinals(cur, next)
		if len(cur) == 0 {
			return nil
		}
	}
	return cur
}

func intersectTwoOrdinals(a, b []int32) []int32 {
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(a) == 0 {
		return nil
	}
	out := make([]int32, 0, len(a))
	if len(b) > len(a)*8 {
		lo := 0
		for _, x := range a {
			idx, found := slices.BinarySearch(b[lo:], x)
			lo += idx
			if found {
				out = append(out, x)
				lo++
			}
			if lo >= len(b) {
				break
			}
		}
		return out
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			out = append(out, a[i])
			i++
			j++
		} else if a[i] < b[j] {
			i++
		} else {
			j++
		}
	}
	return out
}

type phraseClause struct {
	field  string
	tokens []analysis.Token
}

func parsePhraseClause(idx *model.Index, query map[string]any) (phraseClause, bool) {
	body, _ := query["match_phrase"].(map[string]any)
	if len(query) != 1 || len(body) != 1 {
		return phraseClause{}, false
	}
	for field, raw := range body {
		def, _ := mapping.FieldDef(idx, field)
		if opts := def["index_options"]; opts == "docs" || opts == "freqs" {
			return phraseClause{}, false
		}
		ft, _ := def["type"].(string)
		if ft != "text" && ft != "match_only_text" && ft != "search_as_you_type" {
			return phraseClause{}, false
		}
		text, opts := QueryText(raw)
		if options, ok := opts.(map[string]any); ok {
			if slop, ok := jsonv.ToFloat(options["slop"]); ok && slop < 0 {
				return phraseClause{}, false
			}
		}
		c := QueryCtx{Idx: idx}
		phrase := c.preparePhrase(c.quoteAnalyzerName(field, opts), text)
		if phrase.hasSynonyms || len(phrase.tokens) == 0 {
			return phraseClause{}, false
		}
		return phraseClause{field: field, tokens: phrase.tokens}, true
	}
	return phraseClause{}, false
}

func (clause phraseClause) candidates(idx *model.Index) ([]int32, bool) {
	postings := textPostings(idx, clause.field)
	if postings == nil {
		return nil, false
	}
	// A matching phrase must contain even its rarest required token.
	candidates := postings[clause.tokens[0].Term]
	for _, token := range clause.tokens[1:] {
		if found := postings[token.Term]; len(found) < len(candidates) {
			candidates = found
		}
	}
	return candidates, true
}

func phraseCandidates(idx *model.Index, query map[string]any) ([]int32, bool) {
	clause, ok := parsePhraseClause(idx, query)
	if !ok {
		return nil, false
	}
	return clause.candidates(idx)
}

// TextTermCandidates returns documents with any of the already analyzed terms.
func TextTermCandidates(idx *model.Index, field string, terms []string) ([]model.Posting, bool) {
	postings := textPostings(idx, field)
	if postings == nil {
		return nil, false
	}
	ords := unionOrdinals(postings, terms, len(idx.Order))
	out := make([]model.Posting, len(ords))
	for i, ord := range ords {
		out[i] = model.Posting{ID: idx.Order[ord], Ordinal: int(ord)}
	}
	return out, true
}

func textPostings(idx *model.Index, field string) map[string][]int32 {
	def, _ := mapping.FieldDef(idx, field)
	ft, _ := def["type"].(string)
	if (ft != "text" && ft != "match_only_text" && ft != "search_as_you_type") || def["index"] == false || strings.HasPrefix(field, "_") {
		return nil
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return nil
	}
	c := QueryCtx{Idx: idx}
	analyzer := c.indexAnalyzerName(field)
	analysisIndex := mapping.AnalysisIndex(idx)
	st := idx.TextFieldStats(field, textStatsVariant(idx, analyzer), func(values []any, add func(string)) bool {
		for _, value := range values {
			s, _ := jsonv.ScalarString(value)
			for _, token := range analysis.Tokens(analysisIndex, analyzer, s) {
				add(token.Term)
			}
		}
		return true
	})
	return st.TermOrdinals()
}

func inlineKeywordTerms(idx *model.Index, query map[string]any) (string, []string, bool) {
	if body, ok := query["term"].(map[string]any); ok && len(body) == 1 {
		for field, raw := range body {
			if spec, wrapped := raw.(map[string]any); wrapped {
				for name := range spec {
					if name != "value" && name != "boost" && name != "_name" {
						return "", nil, false
					}
				}
				raw = spec["value"]
			}
			if value, ok := raw.(string); ok {
				return field, []string{value}, true
			}
		}
	}
	body, _ := query["terms"].(map[string]any)
	var field string
	var values []any
	for name, raw := range body {
		if name == "boost" || name == "_name" {
			continue
		}
		if field != "" {
			return "", nil, false
		}
		var ok bool
		values, ok = raw.([]any)
		if !ok || name == "" {
			return "", nil, false
		}
		field = name
	}
	if field == "" || len(values) == 0 || len(values) > maxTermsCount(idx) {
		return "", nil, false
	}
	terms := make([]string, len(values))
	for i, value := range values {
		var ok bool
		terms[i], ok = value.(string)
		if !ok {
			return "", nil, false
		}
	}
	return field, terms, true
}

func parseGeoClause(idx *model.Index, query map[string]any) (postingClauseFn, bool) {
	if len(query) != 1 {
		return nil, false
	}
	if bm, ok := query["geo_distance"].(map[string]any); ok {
		if !isSafeGeoDistance(idx, bm) {
			return nil, false
		}
		return func(i *model.Index) ([]model.Posting, bool) {
			return geoDistanceCandidates(i, bm)
		}, true
	}
	if bm, ok := query["geo_bounding_box"].(map[string]any); ok {
		if !isSafeGeoBoundingBox(idx, bm) {
			return nil, false
		}
		return func(i *model.Index) ([]model.Posting, bool) {
			return geoBoundingBoxCandidates(i, bm)
		}, true
	}
	return nil, false
}

func isSafeGeoDistance(idx *model.Index, bm map[string]any) bool {
	distance, hasDist := parseDistanceMeters(bm["distance"])
	if !hasDist || math.IsNaN(distance) || math.IsInf(distance, 0) || distance < 0 {
		return false
	}
	field := ""
	var pointRaw any
	for k, v := range bm {
		switch k {
		case "distance", "distance_type", "boost", "_name", "validation_method", "ignore_unmapped":
			continue
		}
		if field != "" {
			return false
		}
		field = k
		pointRaw = v
	}
	if !isPlainGeoPointField(idx, field) {
		return false
	}
	lat, lon, ok := GeoPointOf(pointRaw)
	return ok && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func isSafeGeoBoundingBox(idx *model.Index, bm map[string]any) bool {
	_, _, _, _, _, ok := parseGeoBBoxSpec(idx, bm)
	return ok
}

func parseGeoBBoxSpec(idx *model.Index, bm map[string]any) (field string, bottom, top, left, right float64, ok bool) {
	var spec map[string]any
	for k, v := range bm {
		switch k {
		case "boost", "_name", "validation_method", "type", "ignore_unmapped":
			continue
		}
		if field != "" {
			return "", 0, 0, 0, 0, false
		}
		field = k
		spec, _ = v.(map[string]any)
	}
	if spec == nil || !isPlainGeoPointField(idx, field) {
		return "", 0, 0, 0, 0, false
	}
	haveTop, haveLeft, haveBottom, haveRight := false, false, false, false
	corner := func(key string) (float64, float64, bool) {
		v, exists := spec[key]
		if !exists {
			return 0, 0, false
		}
		return GeoPointOf(v)
	}
	if lat, lon, ok2 := corner("top_left"); ok2 {
		top, left, haveTop, haveLeft = lat, lon, true, true
	}
	if lat, lon, ok2 := corner("bottom_right"); ok2 {
		bottom, right, haveBottom, haveRight = lat, lon, true, true
	}
	if lat, lon, ok2 := corner("top_right"); ok2 {
		top, right, haveTop, haveRight = lat, lon, true, true
	}
	if lat, lon, ok2 := corner("bottom_left"); ok2 {
		bottom, left, haveBottom, haveLeft = lat, lon, true, true
	}
	if !(haveTop && haveLeft && haveBottom && haveRight) {
		if w, ok2 := spec["wkt"].(string); ok2 {
			t, l, b, r, ok3 := mapping.ParseWktBBox(w)
			if ok3 {
				top, left, bottom, right = t, l, b, r
				haveTop, haveLeft, haveBottom, haveRight = true, true, true, true
			}
		}
	}
	if !(haveTop && haveLeft && haveBottom && haveRight) {
		var ok1, ok2, ok3, ok4 bool
		top, ok1 = jsonv.ToFloat(spec["top"])
		left, ok2 = jsonv.ToFloat(spec["left"])
		bottom, ok3 = jsonv.ToFloat(spec["bottom"])
		right, ok4 = jsonv.ToFloat(spec["right"])
		if !(ok1 && ok2 && ok3 && ok4) {
			return "", 0, 0, 0, 0, false
		}
	}
	if top < bottom || top > 90 || bottom < -90 || left < -180 || left > 180 || right < -180 || right > 180 {
		return "", 0, 0, 0, 0, false
	}
	return field, bottom, top, left, right, true
}

func geoCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	if len(query) != 1 {
		return nil, false
	}
	if bm, ok := query["geo_distance"].(map[string]any); ok {
		return geoDistanceCandidates(idx, bm)
	}
	if bm, ok := query["geo_bounding_box"].(map[string]any); ok {
		return geoBoundingBoxCandidates(idx, bm)
	}
	return nil, false
}

func isPlainGeoPointField(idx *model.Index, field string) bool {
	if field == "" || strings.HasPrefix(field, "_") || strings.Contains(field, "#") {
		return false
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return false
	}
	def, ok := mapping.FieldDef(idx, field)
	if !ok || def["type"] != "geo_point" {
		return false
	}
	if def["index"] == false && def["doc_values"] == false {
		return false
	}
	return true
}

func geoDistanceCandidates(idx *model.Index, bm map[string]any) ([]model.Posting, bool) {
	distance, hasDist := parseDistanceMeters(bm["distance"])
	if !hasDist || math.IsNaN(distance) || math.IsInf(distance, 0) || distance < 0 {
		return nil, false
	}
	field := ""
	var pointRaw any
	for k, v := range bm {
		switch k {
		case "distance", "distance_type", "boost", "_name", "validation_method", "ignore_unmapped":
			continue
		}
		if field != "" {
			return nil, false
		}
		field = k
		pointRaw = v
	}
	if !isPlainGeoPointField(idx, field) {
		return nil, false
	}
	lat, lon, ok := GeoPointOf(pointRaw)
	if !ok || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil, false
	}
	geoIdx := idx.FieldGeoIndex(field, GeoPointOf)
	if geoIdx == nil {
		return nil, false
	}
	degrees := (distance / 6371008.8) * (180.0 / math.Pi)
	bound := degrees*1.01 + 0.001
	south := lat - bound
	north := lat + bound
	if south <= -90.0 || north >= 90.0 {
		return geoIdx.QueryBox(math.Max(-90.0, south), math.Min(90.0, north), -180.0, 180.0), true
	}
	sinB := math.Sin(bound * math.Pi / 180.0)
	cosLat := math.Cos(lat * math.Pi / 180.0)
	if cosLat <= 1e-9 || sinB/cosLat >= 1.0 {
		return geoIdx.QueryBox(south, north, -180.0, 180.0), true
	}
	lonSpan := math.Asin(sinB/cosLat) * (180.0 / math.Pi)
	west := lon - lonSpan
	east := lon + lonSpan
	if west < -180.0 {
		west += 360.0
	}
	if east > 180.0 {
		east -= 360.0
	}
	return geoIdx.QueryBox(south, north, west, east), true
}

func geoBoundingBoxCandidates(idx *model.Index, bm map[string]any) ([]model.Posting, bool) {
	field := ""
	var spec map[string]any
	for k, v := range bm {
		switch k {
		case "boost", "_name", "validation_method", "type", "ignore_unmapped":
			continue
		}
		if field != "" {
			return nil, false
		}
		field = k
		spec, _ = v.(map[string]any)
	}
	if spec == nil || !isPlainGeoPointField(idx, field) {
		return nil, false
	}
	var top, left, bottom, right float64
	haveTop, haveLeft, haveBottom, haveRight := false, false, false, false
	corner := func(key string) (float64, float64, bool) {
		v, ok := spec[key]
		if !ok {
			return 0, 0, false
		}
		return GeoPointOf(v)
	}
	if lat, lon, ok := corner("top_left"); ok {
		top, left, haveTop, haveLeft = lat, lon, true, true
	}
	if lat, lon, ok := corner("bottom_right"); ok {
		bottom, right, haveBottom, haveRight = lat, lon, true, true
	}
	if lat, lon, ok := corner("top_right"); ok {
		top, right, haveTop, haveRight = lat, lon, true, true
	}
	if lat, lon, ok := corner("bottom_left"); ok {
		bottom, left, haveBottom, haveLeft = lat, lon, true, true
	}
	if !(haveTop && haveLeft && haveBottom && haveRight) {
		if w, ok := spec["wkt"].(string); ok {
			t, l, b, r, ok2 := mapping.ParseWktBBox(w)
			if ok2 {
				top, left, bottom, right = t, l, b, r
				haveTop, haveLeft, haveBottom, haveRight = true, true, true, true
			}
		}
	}
	if !(haveTop && haveLeft && haveBottom && haveRight) {
		var ok1, ok2, ok3, ok4 bool
		top, ok1 = jsonv.ToFloat(spec["top"])
		left, ok2 = jsonv.ToFloat(spec["left"])
		bottom, ok3 = jsonv.ToFloat(spec["bottom"])
		right, ok4 = jsonv.ToFloat(spec["right"])
		if !(ok1 && ok2 && ok3 && ok4) {
			return nil, false
		}
	}
	if top < bottom || top > 90 || bottom < -90 || left < -180 || left > 180 || right < -180 || right > 180 {
		return nil, false
	}
	geoIdx := idx.FieldGeoIndex(field, GeoPointOf)
	if geoIdx == nil {
		return nil, false
	}
	// Slight slack ensures boundary float rounding never drops a valid hit;
	// evalGeoBoundingBox still performs the exact check on candidates.
	const eps = 1e-9
	return geoIdx.QueryBox(bottom-eps, top+eps, math.Max(-180.0, left-eps), math.Min(180.0, right+eps)), true
}

func isNumericOrDateType(ftype string) bool {
	switch ftype {
	case "byte", "short", "integer", "long", "unsigned_long",
		"float", "double", "half_float", "scaled_float",
		"date", "date_nanos":
		return true
	}
	return false
}

func parseRangeClause(idx *model.Index, query map[string]any) (postingClauseFn, bool) {
	if len(query) != 1 {
		return nil, false
	}
	rm, ok := query["range"].(map[string]any)
	if !ok || len(rm) != 1 {
		return nil, false
	}
	field, rawCond, _ := singleEntry(rm)
	cond, ok := rawCond.(map[string]any)
	if !ok || field == "" || strings.HasPrefix(field, "_") || strings.Contains(field, "#") {
		return nil, false
	}
	for k := range cond {
		switch k {
		case "gte", "gt", "lte", "lt", "from", "to", "include_lower", "include_upper",
			"boost", "time_zone", "format", "_name":
		default:
			return nil, false
		}
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return nil, false
	}
	def, mapped := mapping.FieldDef(idx, field)
	if !mapped {
		return nil, false
	}
	ftype, _ := def["type"].(string)
	if !isNumericOrDateType(ftype) {
		return nil, false
	}
	if def["index"] == false && def["doc_values"] == false {
		return nil, false
	}
	timeZone, _ := cond["time_zone"].(string)
	format, _ := cond["format"].(string)
	lower, upper := rangeQueryBounds(cond)
	if !lower.Present && !upper.Present {
		return nil, false
	}
	lo := math.Inf(-1)
	hi := math.Inf(1)
	if lower.Present {
		v, err := rangeBoundValue(def, ftype, field, lower.Value, timeZone, format, !lower.Incl)
		if err != nil {
			return nil, false
		}
		f, ok := jsonv.ToFloat(v)
		if !ok || math.IsNaN(f) {
			return nil, false
		}
		slack := math.Max(math.Abs(f)*1e-6, 1.0)
		lo = f - slack
	}
	if upper.Present {
		v, err := rangeBoundValue(def, ftype, field, upper.Value, timeZone, format, upper.Incl)
		if err != nil {
			return nil, false
		}
		f, ok := jsonv.ToFloat(v)
		if !ok || math.IsNaN(f) {
			return nil, false
		}
		slack := math.Max(math.Abs(f)*1e-6, 1.0)
		hi = f + slack
	}
	return func(i *model.Index) ([]model.Posting, bool) {
		if lo > hi {
			return nil, true
		}
		numIdx := i.FieldNumericIndex(field, jsonv.ToFloat)
		if numIdx == nil {
			return nil, false
		}
		return numIdx.QueryRange(lo, hi), true
	}, true
}

func rangeCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	fn, ok := parseRangeClause(idx, query)
	if !ok {
		return nil, false
	}
	return fn(idx)
}
