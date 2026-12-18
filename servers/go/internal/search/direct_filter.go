package search

import (
	"math"
	"strings"

	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// DirectRangePred evaluates a numeric or date range predicate directly against
// a cached NumericSortColumn using RawBits (zero boxing, zero map lookups).
type DirectRangePred struct {
	Field     string
	Col       *model.NumericSortColumn
	Floating  bool
	HasLower  bool
	LowerIncl bool
	LowerInt  int64
	LowerFlt  float64
	HasUpper  bool
	UpperIncl bool
	UpperInt  int64
	UpperFlt  float64
	Boost     float64
}

// Matches checks whether document at 0-based ordinal ord satisfies the range.
// Returns (matched, true) when decided by the numeric column, or (false, false)
// when the document is multi-valued or unparseable and needs fallback.
func (p *DirectRangePred) Matches(ord int) (bool, bool) {
	bits, present, handled := p.Col.RawBits(ord)
	if !handled {
		return false, false
	}
	if !present {
		return false, true
	}
	if p.Floating {
		v := math.Float64frombits(bits)
		if p.HasLower {
			if p.LowerIncl {
				if v < p.LowerFlt {
					return false, true
				}
			} else if v <= p.LowerFlt {
				return false, true
			}
		}
		if p.HasUpper {
			if p.UpperIncl {
				if v > p.UpperFlt {
					return false, true
				}
			} else if v >= p.UpperFlt {
				return false, true
			}
		}
		return true, true
	}
	v := int64(bits)
	if p.HasLower {
		if p.LowerIncl {
			if v < p.LowerInt {
				return false, true
			}
		} else if v <= p.LowerInt {
			return false, true
		}
	}
	if p.HasUpper {
		if p.UpperIncl {
			if v > p.UpperInt {
				return false, true
			}
		} else if v >= p.UpperInt {
			return false, true
		}
	}
	return true, true
}

func parseDirectRangePred(idx *model.Index, query map[string]any) (*DirectRangePred, bool) {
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
	boost := 1.0
	for k, v := range cond {
		switch k {
		case "gte", "gt", "lte", "lt", "from", "to", "include_lower", "include_upper",
			"time_zone", "format":
		case "boost":
			bf, ok := jsonv.ToFloat(v)
			if !ok || math.IsNaN(bf) || bf < 0 {
				return nil, false
			}
			boost = bf
		default:
			// _name, relation, etc. -> fallback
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
	floating, numeric := ordinalNumericType(ftype)
	if !numeric || ftype == "date_nanos" {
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
	col := idx.SortNumericColumn(field, floating)
	if col == nil {
		return nil, false
	}
	pred := &DirectRangePred{
		Field:     field,
		Col:       col,
		Floating:  floating,
		HasLower:  lower.Present,
		LowerIncl: lower.Incl,
		HasUpper:  upper.Present,
		UpperIncl: upper.Incl,
		Boost:     boost,
	}
	if lower.Present {
		v, err := rangeBoundValue(def, ftype, field, lower.Value, timeZone, format, !lower.Incl)
		if err != nil {
			return nil, false
		}
		if floating {
			f, ok := jsonv.ToFloat(v)
			if !ok || math.IsNaN(f) {
				return nil, false
			}
			pred.LowerFlt = f
		} else {
			n, ok := jsonv.ToInt64(v)
			if !ok {
				f, ok := jsonv.ToFloat(v)
				if !ok || math.IsNaN(f) {
					return nil, false
				}
				if lower.Incl {
					n = int64(math.Ceil(f))
				} else {
					n = int64(math.Floor(f))
				}
			}
			pred.LowerInt = n
		}
	}
	if upper.Present {
		v, err := rangeBoundValue(def, ftype, field, upper.Value, timeZone, format, upper.Incl)
		if err != nil {
			return nil, false
		}
		if floating {
			f, ok := jsonv.ToFloat(v)
			if !ok || math.IsNaN(f) {
				return nil, false
			}
			pred.UpperFlt = f
		} else {
			n, ok := jsonv.ToInt64(v)
			if !ok {
				f, ok := jsonv.ToFloat(v)
				if !ok || math.IsNaN(f) {
					return nil, false
				}
				if upper.Incl {
					n = int64(math.Floor(f))
				} else {
					n = int64(math.Ceil(f))
				}
			}
			pred.UpperInt = n
		}
	}
	return pred, true
}

// DirectFilter evaluates constant-score filter queries (bool.filter over
// keyword term/terms + numeric/date range clauses, or a bare numeric/date
// range query) directly over cached postings and NumericSortColumns.
type DirectFilter struct {
	BaseOrds []int32            // nil => scan 0..len(idx.Order)-1
	Ranges   []*DirectRangePred // numeric/date range predicates to check
	Score    float64            // constant score (0.0 for bool.filter, boost for bare range)
	Empty    bool
}

// PrepareDirectFilter builds a DirectFilter when query is either:
//   - a bare numeric `term` or numeric/date `range` on a column-backed field, or
//   - a `bool` query containing ONLY `filter` clauses (each a keyword term/terms
//     or a column-backed numeric/date range).
func PrepareDirectFilter(idx *model.Index, query map[string]any) (*DirectFilter, bool) {
	if idx == nil || len(query) != 1 {
		return nil, false
	}
	// Bare range query
	if _, isRange := query["range"]; isRange {
		pred, ok := parseDirectRangePred(idx, query)
		if !ok {
			return nil, false
		}
		if !pred.Col.AllSingle() {
			return nil, false
		}
		return &DirectFilter{
			Ranges: []*DirectRangePred{pred},
			Score:  pred.Boost,
		}, true
	}
	// Bare numeric term query (e.g. {"term": {"cat": 3}})
	if tm, isTerm := query["term"].(map[string]any); isTerm && len(tm) == 1 {
		field, rawVal, _ := singleEntry(tm)
		boost := 1.0
		val := rawVal
		if vm, ok := rawVal.(map[string]any); ok {
			for k := range vm {
				switch k {
				case "value", "boost", "_name":
				default:
					return nil, false
				}
			}
			if vm["_name"] != nil {
				return nil, false
			}
			var hasVal bool
			val, hasVal = vm["value"]
			if !hasVal {
				return nil, false
			}
			if b, ok := jsonv.ToFloat(vm["boost"]); ok {
				boost = b
			}
		}
		if _, nested := nestedAncestorPath(idx, field); nested {
			return nil, false
		}
		def, mapped := mapping.FieldDef(idx, field)
		if !mapped || (def["index"] == false && def["doc_values"] == false) {
			return nil, false
		}
		ftype, _ := def["type"].(string)
		floating, numeric := ordinalNumericType(ftype)
		if !numeric || ftype == "date" || ftype == "date_nanos" || (!floating && hasFractionalNumericValue(val)) {
			return nil, false
		}
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return nil, false
		}
		pred := &DirectRangePred{
			Field: field, Floating: floating, Boost: boost,
			HasLower: true, LowerIncl: true, HasUpper: true, UpperIncl: true,
		}
		if floating {
			v, ok := jsonv.ToFloat(parsed[0])
			// A range comparison treats both signs of zero as equal.
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) || (v == 0 && ftype != "scaled_float") {
				return nil, false
			}
			pred.LowerFlt, pred.UpperFlt = v, v
		} else {
			v, ok := jsonv.ToInt64(parsed[0])
			if !ok {
				return nil, false
			}
			pred.LowerInt, pred.UpperInt = v, v
		}
		pred.Col = idx.SortNumericColumn(field, floating)
		if pred.Col == nil || !pred.Col.AllSingle() {
			return nil, false
		}
		return &DirectFilter{Ranges: []*DirectRangePred{pred}, Score: boost}, true
	}
	// bool.filter only
	bm, isBool := query["bool"].(map[string]any)
	if !isBool || len(bm) == 0 {
		return nil, false
	}
	for k := range bm {
		switch k {
		case "filter", "boost":
		default:
			return nil, false
		}
	}
	rawFilter, hasFilter := bm["filter"]
	if !hasFilter {
		return nil, false
	}
	var clauses []map[string]any
	switch f := rawFilter.(type) {
	case map[string]any:
		clauses = []map[string]any{f}
	case []any:
		if len(f) == 0 {
			return nil, false
		}
		clauses = make([]map[string]any, 0, len(f))
		for _, item := range f {
			cm, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			clauses = append(clauses, cm)
		}
	default:
		return nil, false
	}

	var kwLists [][]int32
	var ranges []*DirectRangePred
	for _, cl := range clauses {
		if kw, ok := parseKeywordClause(idx, cl, false); ok {
			ords, ok := kw.candidates(idx)
			if !ok {
				return nil, false
			}
			if len(ords) == 0 {
				return &DirectFilter{Empty: true, Score: 0}, true
			}
			kwLists = append(kwLists, ords)
			continue
		}
		if rp, ok := parseDirectRangePred(idx, cl); ok {
			if !rp.Col.AllSingle() {
				return nil, false
			}
			ranges = append(ranges, rp)
			continue
		}
		return nil, false
	}

	var baseOrds []int32
	if len(kwLists) == 1 {
		baseOrds = kwLists[0]
	} else if len(kwLists) > 1 {
		baseOrds = kwLists[0]
		for i := 1; i < len(kwLists); i++ {
			baseOrds = intersectSortedOrdinals(baseOrds, kwLists[i])
			if len(baseOrds) == 0 {
				return &DirectFilter{Empty: true, Score: 0}, true
			}
		}
	}

	return &DirectFilter{
		BaseOrds: baseOrds,
		Ranges:   ranges,
		Score:    0,
	}, true
}

// EvalTopScores evaluates a constant-score DirectFilter for plain score-sorted
// queries. Once `limit` hits are collected, remaining matches only increment
// total without touching idx.Order or allocating MultiHit.
func (df *DirectFilter) EvalTopScores(
	idx *model.Index,
	limit int,
	allLive bool,
	hasPending bool,
	hasMinScore bool,
	minScore float64,
) ([]MultiHit, int) {
	if df.Empty || (hasMinScore && !(df.Score >= minScore)) {
		return nil, 0
	}
	hits := make([]MultiHit, 0, limit)
	total := 0
	order := idx.Order
	df.ForEachMatch(idx, allLive, hasPending, func(ord int32) {
		total++
		if len(hits) < limit {
			hits = append(hits, MultiHit{
				Idx:        idx,
				Id:         order[ord],
				Score:      df.Score,
				DocOrdinal: int(ord) + 1,
			})
		}
	})
	return hits, total
}

// ForEachMatch invokes fn(ord) for every matching live document in ascending
// ordinal order.
func (df *DirectFilter) ForEachMatch(
	idx *model.Index,
	allLive bool,
	hasPending bool,
	fn func(ord int32),
) {
	if df.Empty {
		return
	}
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

	// Fast path: base keyword ordinals + 0 or 1 range predicate
	if df.BaseOrds != nil {
		switch len(df.Ranges) {
		case 0:
			if allLive {
				for _, ord := range df.BaseOrds {
					fn(ord)
				}
			} else {
				for _, ord := range df.BaseOrds {
					if isLive(ord) {
						fn(ord)
					}
				}
			}
			return
		case 1:
			rp := df.Ranges[0]
			if allLive {
				for _, ord := range df.BaseOrds {
					if ok, _ := rp.Matches(int(ord)); ok {
						fn(ord)
					}
				}
			} else {
				for _, ord := range df.BaseOrds {
					if ok, _ := rp.Matches(int(ord)); ok && isLive(ord) {
						fn(ord)
					}
				}
			}
			return
		default:
			for _, ord := range df.BaseOrds {
				matched := true
				for _, rp := range df.Ranges {
					if ok, _ := rp.Matches(int(ord)); !ok {
						matched = false
						break
					}
				}
				if matched && isLive(ord) {
					fn(ord)
				}
			}
			return
		}
	}

	// Full scan over 0..len(order)-1 with 1+ range predicates
	n := len(order)
	if len(df.Ranges) == 1 {
		rp := df.Ranges[0]
		if !rp.Floating && rp.HasLower && rp.HasUpper && rp.LowerIncl && rp.UpperIncl && rp.LowerInt == rp.UpperInt {
			visit := fn
			if !allLive {
				visit = func(ord int32) {
					if isLive(ord) {
						fn(ord)
					}
				}
			}
			rp.Col.ForEachRawEqual(uint64(rp.LowerInt), visit)
			return
		}
		if allLive {
			for ord := 0; ord < n; ord++ {
				if ok, _ := rp.Matches(ord); ok {
					fn(int32(ord))
				}
			}
		} else {
			for ord := 0; ord < n; ord++ {
				if ok, _ := rp.Matches(ord); ok && isLive(int32(ord)) {
					fn(int32(ord))
				}
			}
		}
		return
	}
	for ord := 0; ord < n; ord++ {
		matched := true
		for _, rp := range df.Ranges {
			if ok, _ := rp.Matches(ord); !ok {
				matched = false
				break
			}
		}
		if matched && isLive(int32(ord)) {
			fn(int32(ord))
		}
	}
}

func intersectSortedOrdinals(a, b []int32) []int32 {
	if len(a) > len(b) {
		a, b = b, a
	}
	out := make([]int32, 0, len(a))
	j := 0
	nb := len(b)
	for _, x := range a {
		for j < nb && b[j] < x {
			j++
		}
		if j >= nb {
			break
		}
		if b[j] == x {
			out = append(out, x)
			j++
		}
	}
	return out
}
