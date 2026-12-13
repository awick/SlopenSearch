package search

import (
	"encoding/json"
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

// CandidateDocs iterates the search view in document order. Supported queries
// use postings to narrow candidates before ordinary filtering and scoring.
func CandidateDocs(idx *model.Index, query map[string]any) iter.Seq2[int, string] {
	postings, ok := keywordCandidates(idx, query)
	if !ok {
		postings, ok = phraseCandidates(idx, query)
	}
	if !ok {
		postings, ok = rangeCandidates(idx, query)
	}
	if !ok {
		postings, ok = geoCandidates(idx, query)
	}
	if !ok {
		postings, ok = boolCandidates(idx, query)
	}
	if !ok {
		return slices.All(idx.Order)
	}
	return func(yield func(int, string) bool) {
		for _, posting := range postings {
			if !yield(posting.Ordinal, posting.ID) {
				return
			}
		}
	}
}

func keywordCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	clause, ok := parseKeywordClause(idx, query, false)
	if !ok {
		return nil, false
	}
	return clause.candidates(idx)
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

func (clause keywordClause) candidates(idx *model.Index) ([]model.Posting, bool) {
	postings := idx.FieldPostings(clause.field, "keyword", func(values []any, add func(string)) bool {
		for _, value := range values {
			s, ok := value.(string)
			if !ok {
				return false
			}
			add(s)
		}
		return true
	})
	if postings == nil {
		return nil, false
	}
	for i, term := range clause.terms {
		clause.terms[i] = mapping.NormalizeQueryValue(idx, clause.field, term)
	}
	return unionPostings(postings, clause.terms, idx.Order), true
}

func boolCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	body, _ := query["bool"].(map[string]any)
	if len(query) != 1 || len(body) == 0 {
		return nil, false
	}
	for key := range body {
		switch key {
		case "must", "filter", "should", "must_not", "minimum_should_match", "boost", "adjust_pure_negative", "_name":
		default:
			return nil, false
		}
	}
	var required []keywordClause
	for _, key := range []string{"must", "filter", "should", "must_not"} {
		for _, raw := range AsQueryList(body[key]) {
			q, _ := raw.(map[string]any)
			if all, ok := q["match_all"].(map[string]any); len(q) == 1 && ok && all != nil {
				continue
			}
			clause, safe := parseKeywordClause(idx, q, true)
			if !safe {
				// Keep evaluator errors visible for clauses that may fail during
				// evaluation, including clauses that aren't used for selection.
				return nil, false
			}
			if key == "must" || key == "filter" {
				required = append(required, clause)
			}
		}
	}
	var best []model.Posting
	indexed := false
	for _, clause := range required {
		if candidates, ok := clause.candidates(idx); ok && (!indexed || len(candidates) < len(best)) {
			best, indexed = candidates, true
			if len(best) == 0 {
				break
			}
		}
	}
	return best, indexed
}

func unionPostings(postings map[string][]model.Posting, terms, order []string) []model.Posting {
	if len(terms) == 1 {
		return postings[terms[0]]
	}
	seenTerms := make(map[string]struct{}, len(terms))
	lists := make([][]model.Posting, 0, len(terms))
	first, last, entries := len(order), 0, 0
	for _, term := range terms {
		list := postings[term]
		_, seen := seenTerms[term]
		if seen || len(list) == 0 {
			continue
		}
		seenTerms[term] = struct{}{}
		lists = append(lists, list)
		first = min(first, list[0].Ordinal)
		last = max(last, list[len(list)-1].Ordinal)
		entries += len(list)
	}
	switch len(lists) {
	case 0:
		return nil
	case 1:
		return lists[0]
	}
	// A bitmap emits dense unions in document order without a hash table
	// of ordinals or a sort. Sparse unions avoid scanning a large empty span.
	if (last-first)/32 <= entries {
		return densePostingUnion(lists, first, last, order)
	}
	seen := make(map[int]bool, entries)
	candidates := make([]model.Posting, 0, entries)
	for _, list := range lists {
		for _, posting := range list {
			if !seen[posting.Ordinal] {
				seen[posting.Ordinal] = true
				candidates = append(candidates, posting)
			}
		}
	}
	slices.SortFunc(candidates, func(a, b model.Posting) int { return a.Ordinal - b.Ordinal })
	return candidates
}

func densePostingUnion(lists [][]model.Posting, first, last int, order []string) []model.Posting {
	words := make([]uint64, (last-first)/64+1)
	for _, list := range lists {
		for _, posting := range list {
			offset := posting.Ordinal - first
			words[offset/64] |= 1 << (offset % 64)
		}
	}
	count := 0
	for _, word := range words {
		count += bits.OnesCount64(word)
	}
	candidates := make([]model.Posting, 0, count)
	for i, word := range words {
		for word != 0 {
			ordinal := first + 64*i + bits.TrailingZeros64(word)
			candidates = append(candidates, model.Posting{ID: order[ordinal], Ordinal: ordinal})
			word &= word - 1
		}
	}
	return candidates
}

func phraseCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
	body, _ := query["match_phrase"].(map[string]any)
	if len(query) != 1 || len(body) != 1 {
		return nil, false
	}
	for field, raw := range body {
		def, _ := mapping.FieldDef(idx, field)
		if opts := def["index_options"]; opts == "docs" || opts == "freqs" {
			return nil, false
		}
		ft, _ := def["type"].(string)
		if ft != "text" && ft != "match_only_text" && ft != "search_as_you_type" {
			return nil, false
		}
		text, opts := QueryText(raw)
		if options, ok := opts.(map[string]any); ok {
			if slop, ok := jsonv.ToFloat(options["slop"]); ok && slop < 0 {
				return nil, false
			}
		}
		c := QueryCtx{Idx: idx}
		phrase := c.preparePhrase(c.quoteAnalyzerName(field, opts), text)
		if phrase.hasSynonyms || len(phrase.tokens) == 0 {
			return nil, false
		}
		postings := textPostings(idx, field)
		if postings == nil {
			return nil, false
		}
		// A matching phrase must contain even its rarest required token.
		candidates := postings[phrase.tokens[0].Term]
		for _, token := range phrase.tokens[1:] {
			if found := postings[token.Term]; len(found) < len(candidates) {
				candidates = found
			}
		}
		return candidates, true
	}
	return nil, false
}

// TextTermCandidates returns documents with any of the already analyzed terms.
func TextTermCandidates(idx *model.Index, field string, terms []string) ([]model.Posting, bool) {
	postings := textPostings(idx, field)
	if postings == nil {
		return nil, false
	}
	return unionPostings(postings, terms, idx.Order), true
}

func textPostings(idx *model.Index, field string) map[string][]model.Posting {
	def, _ := mapping.FieldDef(idx, field)
	ft, _ := def["type"].(string)
	if (ft != "text" && ft != "match_only_text" && ft != "search_as_you_type") || def["index"] == false || strings.HasPrefix(field, "_") {
		return nil
	}
	if _, nested := nestedAncestorPath(idx, field); nested {
		return nil
	}
	// Analyzer settings can change independently of mappings and doc values.
	settings, err := json.Marshal(idx.Settings)
	if err != nil {
		return nil
	}
	c := QueryCtx{Idx: idx}
	analyzer := c.indexAnalyzerName(field)
	analysisIndex := mapping.AnalysisIndex(idx)
	return idx.FieldPostings(field, "text\x00"+analyzer+"\x00"+string(settings), func(values []any, add func(string)) bool {
		for _, value := range values {
			s, _ := jsonv.ScalarString(value)
			for _, token := range analysis.Tokens(analysisIndex, analyzer, s) {
				add(token.Term)
			}
		}
		return true
	})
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

func rangeCandidates(idx *model.Index, query map[string]any) ([]model.Posting, bool) {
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
	if lo > hi {
		return nil, true
	}
	numIdx := idx.FieldNumericIndex(field, jsonv.ToFloat)
	if numIdx == nil {
		return nil, false
	}
	return numIdx.QueryRange(lo, hi), true
}
