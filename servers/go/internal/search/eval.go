// Package search evaluates queries against the documents of an index: the
// query DSL (QueryCtx), scoring, sorting specs, highlighting, source
// filtering, inner hits, k-NN queries, and the script glue (painless and
// expressions) used by script queries, scores and fields.
package search

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"slopensearch/internal/analysis"
	"slopensearch/internal/apierr"
	"slopensearch/internal/dates"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
	"slopensearch/internal/settings"
	"slopensearch/internal/zone"
)

// ---------------------------------------------------------------------------
// Query evaluation against indexed (doc values) field values.
// ---------------------------------------------------------------------------

// QueryCtx evaluates queries against one document of an index.
type QueryCtx struct {
	Idx          *model.Index
	ID           string
	Doc          map[string]any
	vals         model.DocFieldValues
	valBuf       [1]any
	valsBuilt    bool
	plan         *QueryPlan
	docOrdinal   int
	NestedPath   string
	NestedRoot   map[string]any
	nestedOffset int
	nestedParent any
	CheckQuery   func(any) *apierr.Error
}

func (c *QueryCtx) nestedMeta() map[string]any {
	if c.NestedRoot == nil {
		return nil
	}
	field := c.NestedPath
	if i := strings.LastIndex(field, "."); i >= 0 {
		field = field[i+1:]
	}
	meta := map[string]any{"field": field, "offset": int64(c.nestedOffset)}
	parent, ok := c.nestedParent.(map[string]any)
	if !ok || parent == nil {
		return meta
	}
	out := map[string]any{}
	for k, v := range parent {
		out[k] = v
	}
	cur := out
	for {
		next, ok := cur["_nested"].(map[string]any)
		if !ok {
			break
		}
		cur = next
	}
	cur["_nested"] = meta
	return out
}

func NewQueryCtxForDoc(idx *model.Index, id string, doc map[string]any) *QueryCtx {
	if _, ok := idx.DocValues[id]; ok {
		return &QueryCtx{Idx: idx, ID: id, Doc: doc}
	}
	c := mapping.NewParseContext(idx, id)
	c.Doc = doc
	if err := c.BuildDocValues(); err != nil {
		return &QueryCtx{Idx: idx, ID: id, Doc: doc}
	}
	return &QueryCtx{Idx: idx, ID: id, Doc: doc, vals: c.Values}
}

func (c *QueryCtx) sourceDoc() map[string]any {
	if c.Doc != nil {
		return c.Doc
	}
	if c.Idx != nil && c.ID != "" {
		if doc, ok := c.Idx.DocSource(c.ID); ok {
			c.Doc = doc
			return doc
		}
	}
	return nil
}

func (c *QueryCtx) rawValues() (model.DocFieldValues, bool) {
	if !c.vals.IsNil() {
		return c.vals, true
	}
	if dv, ok := c.Idx.DocValues[c.ID]; ok {
		return dv, true
	}
	if !c.valsBuilt {
		c.valsBuilt = true
		if doc := c.sourceDoc(); doc != nil {
			pc := mapping.NewParseContext(c.Idx, c.ID)
			pc.Doc = doc
			if err := pc.BuildDocValues(); err == nil {
				c.vals = pc.Values
				return c.vals, true
			}
		}
	}
	return model.DocFieldValues{}, false
}

func (c *QueryCtx) Values(field string) ([]any, bool) {
	return c.valuesResolved(field, c.fieldInfo(field).resolved)
}

func (c *QueryCtx) valuesResolved(field, resolved string) ([]any, bool) {
	if resolved == "_id" {
		return []any{c.ID}, true
	}
	if resolved == "_routing" {
		if rv, ok := c.Idx.Routing[c.ID]; ok && rv != "" {
			return []any{rv}, true
		}
		return nil, false
	}
	if c.NestedRoot != nil {
		if resolved == c.NestedPath {
			return []any{c.NestedRoot}, true
		}
		prefix := c.NestedPath + "."
		if strings.HasPrefix(resolved, prefix) {
			return nestedObjectValues(c.NestedRoot, strings.TrimPrefix(resolved, prefix))
		}
		return nil, false
	}
	if _, nested := nestedAncestorPath(c.Idx, resolved); nested && !nestedAncestorIncluded(c.Idx, resolved) {
		return nil, false
	}
	if dv, ok := c.rawValues(); ok {
		if vals, ok := dv.GetInto(resolved, &c.valBuf); ok {
			return vals, len(vals) > 0
		}
		if resolved != field {
			if vals, ok := dv.GetInto(field, &c.valBuf); ok {
				return vals, len(vals) > 0
			}
		}
	}
	return nil, false
}

func expandNestedValue(v any) []any {
	if arr, ok := v.([]any); ok {
		var out []any
		for _, e := range arr {
			out = append(out, expandNestedValue(e)...)
		}
		return out
	}
	return []any{v}
}

func nestedObjectValues(root map[string]any, path string) ([]any, bool) {
	if path == "" {
		return []any{root}, true
	}
	cur := []any{root}
	for _, part := range strings.Split(path, ".") {
		var next []any
		for _, v := range cur {
			for _, item := range expandNestedValue(v) {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if nv, ok := m[part]; ok {
					next = append(next, expandNestedValue(nv)...)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil, false
		}
	}
	return cur, len(cur) > 0
}

func nestedObjectsAt(root map[string]any, path string) []map[string]any {
	if path == "" {
		return []map[string]any{root}
	}
	cur := []any{root}
	for _, part := range strings.Split(path, ".") {
		var next []any
		for _, v := range cur {
			for _, item := range expandNestedValue(v) {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if nv, ok := m[part]; ok {
					next = append(next, expandNestedValue(nv)...)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			return nil
		}
	}
	var out []map[string]any
	for _, v := range cur {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func nestedAncestorPath(idx *model.Index, field string) (string, bool) {
	if !strings.Contains(field, ".") {
		return "", false
	}
	props, _ := idx.Mappings["properties"].(map[string]any)
	cur := props
	prefix := ""
	parts := strings.Split(field, ".")
	for i := 0; i < len(parts)-1; i++ {
		def, ok := cur[parts[i]].(map[string]any)
		if !ok {
			return "", false
		}
		if prefix == "" {
			prefix = parts[i]
		} else {
			prefix += "." + parts[i]
		}
		if t, _ := def["type"].(string); t == "nested" {
			return prefix, true
		}
		sub, _ := def["properties"].(map[string]any)
		if sub == nil {
			return "", false
		}
		cur = sub
	}
	return "", false
}

// nestedAncestorIncluded reports whether a field under a nested ancestor is
// also indexed at the parent/root because of include_in_parent/include_in_root.
func nestedAncestorIncluded(idx *model.Index, field string) bool {
	props, _ := idx.Mappings["properties"].(map[string]any)
	cur := props
	parts := strings.Split(field, ".")
	for i := 0; i < len(parts)-1; i++ {
		def, ok := cur[parts[i]].(map[string]any)
		if !ok {
			return false
		}
		if t, _ := def["type"].(string); t == "nested" {
			if b, ok := def["include_in_parent"].(bool); ok && b {
				return true
			}
			if b, ok := def["include_in_root"].(bool); ok && b {
				return true
			}
		}
		sub, _ := def["properties"].(map[string]any)
		if sub == nil {
			return false
		}
		cur = sub
	}
	return false
}

func (c *QueryCtx) hasField(field string) bool {
	resolved := mapping.ResolveAliasField(c.Idx, field)
	if resolved == "_id" {
		return true
	}
	if def, ok := mapping.FieldDef(c.Idx, resolved); ok {
		notIndexed := false
		if iv, ok := def["index"].(bool); ok && !iv {
			notIndexed = true
		}
		noDocValues := false
		if dv, ok := def["doc_values"].(bool); ok && !dv {
			noDocValues = true
		}
		if notIndexed && noDocValues {
			return false
		}
	}
	if c.NestedRoot != nil {
		if resolved == c.NestedPath {
			return true
		}
		prefix := c.NestedPath + "."
		if strings.HasPrefix(resolved, prefix) {
			_, ok := nestedObjectValues(c.NestedRoot, strings.TrimPrefix(resolved, prefix))
			return ok
		}
		return false
	}
	if _, nested := nestedAncestorPath(c.Idx, resolved); nested {
		return false
	}
	if dv, ok := c.rawValues(); ok {
		if _, ok := dv.First(resolved); ok {
			return true
		}
		prefix := resolved + "."
		found := false
		dv.ForEach(func(path string, _ []any) {
			if !found && strings.HasPrefix(path, prefix) {
				found = true
			}
		})
		if found {
			return true
		}
	}
	return false
}

// flatObjectRoot returns the nearest ancestor mapped as flat_object, if any.
func flatObjectRoot(idx *model.Index, field string) (string, bool) {
	parts := strings.Split(field, ".")
	for i := len(parts) - 1; i >= 1; i-- {
		prefix := strings.Join(parts[:i], ".")
		if def, ok := mapping.FieldDef(idx, prefix); ok {
			if t, _ := def["type"].(string); t == "flat_object" {
				return prefix, true
			}
		}
	}
	return "", false
}

func SortFieldMapped(idx *model.Index, field string) bool {
	if _, ok := mapping.FieldDef(idx, field); ok {
		return true
	}
	_, ok := flatObjectRoot(idx, field)
	return ok
}

func objectPaths(idx *model.Index) map[string]bool {
	out := map[string]bool{}
	var walk func(prefix string, props map[string]any)
	walk = func(prefix string, props map[string]any) {
		for name, raw := range props {
			def, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			path := name
			if prefix != "" {
				path = prefix + "." + name
			}
			if sub, ok := def["properties"].(map[string]any); ok {
				out[path] = true
				walk(path, sub)
			}
		}
	}
	props, _ := idx.Mappings["properties"].(map[string]any)
	walk("", props)
	return out
}

// ---------------------------------------------------------------------------
// typed comparisons
// ---------------------------------------------------------------------------

func numericEqual(a, b any) bool {
	if ua, ok := a.(uint64); ok {
		if ub, ok := b.(uint64); ok {
			return ua == ub
		}
		if ib, ok := jsonv.ToInt64(b); ok && ib >= 0 {
			return ua == uint64(ib)
		}
		return false
	}
	if ub, ok := b.(uint64); ok {
		if ia, ok := jsonv.ToInt64(a); ok && ia >= 0 {
			return ub == uint64(ia)
		}
	}
	if ia, ok := jsonv.ToInt64(a); ok {
		if ib, ok := jsonv.ToInt64(b); ok {
			return ia == ib
		}
	}
	af, aok := jsonv.ToFloat(a)
	bf, bok := jsonv.ToFloat(b)
	return aok && bok && af == bf
}

func numericTermEqual(ftype string, value, term any) bool {
	switch ftype {
	case "float", "double", "half_float":
		v, vok := jsonv.ToFloat(value)
		t, tok := jsonv.ToFloat(term)
		return vok && tok && math.Float64bits(v) == math.Float64bits(t)
	default:
		return numericEqual(value, term)
	}
}

func numericLess(a, b any) int {
	if ua, ok := a.(uint64); ok {
		var ub uint64
		if v, ok := b.(uint64); ok {
			ub = v
		} else if ib, ok := jsonv.ToInt64(b); ok && ib >= 0 {
			ub = uint64(ib)
		} else {
			bf, _ := jsonv.ToFloat(b)
			if float64(ua) < bf {
				return -1
			} else if float64(ua) > bf {
				return 1
			}
			return 0
		}
		switch {
		case ua < ub:
			return -1
		case ua > ub:
			return 1
		}
		return 0
	}
	if ub, ok := b.(uint64); ok {
		if ia, ok := jsonv.ToInt64(a); ok {
			if ia < 0 {
				return -1
			}
			switch {
			case uint64(ia) < ub:
				return -1
			case uint64(ia) > ub:
				return 1
			}
			return 0
		}
	}
	if ia, ok := jsonv.ToInt64(a); ok {
		if ib, ok := jsonv.ToInt64(b); ok {
			switch {
			case ia < ib:
				return -1
			case ia > ib:
				return 1
			}
			return 0
		}
	}
	af, aok := jsonv.ToFloat(a)
	bf, bok := jsonv.ToFloat(b)
	if aok && bok {
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		}
		return 0
	}
	as, _ := jsonv.ToString(a)
	bs, _ := jsonv.ToString(b)
	return strings.Compare(as, bs)
}

// termDateParseError reshapes a date parse failure from a term-level query
// into the parse_exception wrapper OpenSearch reports for it.
func termDateParseError(err *apierr.Error) *apierr.Error {
	inner := err.Reason
	if err.CausedBy != nil && err.CausedBy.Reason != "" {
		inner = err.CausedBy.Reason
	}
	return &apierr.Error{Type: "parse_exception", Status: 400,
		Reason: inner + ": [" + inner + "]",
		CausedBy: &apierr.Error{Type: "illegal_argument_exception", Reason: inner,
			CausedBy: &apierr.Error{Type: "date_time_parse_exception",
				Reason: "Failed to parse with all enclosed parsers"}}}
}

// parseTermValue converts a term query value into the indexed representation
// for the field type.
func parseTermValue(ftype string, def map[string]any, v any) ([]any, *apierr.Error) {
	if s, ok := v.(string); ok && isQueryNumberType(ftype) {
		if err := checkQueryNumber(ftype, s); err != nil {
			return nil, err
		}
		if ftype != "long" && ftype != "unsigned_long" {
			// converted from the double; long goes through Long.parseLong
			v = strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
		}
	}
	switch ftype {
	case "integer", "long", "short", "byte", "unsigned_long":
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		parsed, err := ctx.ParseIntValue("_value", ftype, def, v)
		if err != nil {
			return nil, err
		}
		return []any{parsed}, nil
	case "float", "double", "half_float", "scaled_float":
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		parsed, err := ctx.ParseFloatValue("_value", ftype, def, v)
		if err != nil {
			return nil, err
		}
		return []any{parsed}, nil
	case "boolean":
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		parsed, err := ctx.ParseBooleanValue("_value", def, v)
		if err != nil {
			return nil, err
		}
		return []any{parsed}, nil
	case "date", "date_nanos":
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		typ := ftype
		parsed, err := ctx.ParseDateValue("_value", typ, def, v)
		if err != nil {
			return nil, err
		}
		return []any{parsed}, nil
	case "ip":
		s, isStr := jsonv.ScalarString(v)
		if isStr && strings.Contains(s, "/") {
			_, ipnet, err := net.ParseCIDR(s)
			if err != nil {
				ones := 0
				ipPart := s
				if i := strings.LastIndex(s, "/"); i >= 0 {
					ipPart = s[:i]
					ones, _ = strconv.Atoi(s[i+1:])
				}
				if net.ParseIP(ipPart) != nil {
					max := 32
					if strings.Contains(ipPart, ":") {
						max = 128
					}
					if ones < 0 || ones > max {
						return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
							Reason: fmt.Sprintf("Illegal prefix length [%d] in [%s]. Must be 0-32 for IPv4 ranges, 0-128 for IPv6 ranges", ones, s)}
					}
				}
				return nil, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: fmt.Sprintf("'%s' is not an IP string literal.", s)}
			}
			return []any{canonicalIP(ipnet.String())}, nil
		}
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		parsed, err := ctx.ParseIPValue("_value", v)
		if err != nil {
			return nil, err
		}
		return []any{parsed}, nil
	case "integer_range", "float_range", "long_range", "double_range", "date_range", "ip_range":
		ctx := &mapping.ParseContext{Idx: nil, IndexCoerce: true}
		base := strings.TrimSuffix(ftype, "_range")
		switch base {
		case "date":
			parsed, err := ctx.ParseDateValue("_value", "date", def, v)
			if err != nil {
				return nil, err
			}
			return []any{parsed}, nil
		case "ip":
			parsed, err := ctx.ParseIPValue("_value", v)
			if err != nil {
				return nil, err
			}
			return []any{parsed}, nil
		case "integer", "long":
			parsed, err := ctx.ParseIntValue("_value", base, def, v)
			if err != nil {
				return nil, err
			}
			return []any{parsed}, nil
		case "float", "double":
			parsed, err := ctx.ParseFloatValue("_value", base, def, v)
			if err != nil {
				return nil, err
			}
			return []any{parsed}, nil
		}
		return []any{v}, nil
	default:
		s, ok := jsonv.ScalarString(v)
		if !ok {
			s = mapping.PreviewValue(v)
		}
		return []any{s}, nil
	}
}

// ipContains reports whether needle (an IP or CIDR) covers the doc value.
func ipContains(host, needle string) bool {
	if strings.Contains(needle, "/") {
		_, network, err := net.ParseCIDR(needle)
		if err != nil {
			return false
		}
		ip := net.ParseIP(host)
		return ip != nil && network.Contains(ip)
	}
	return host == canonicalIP(needle)
}

func canonicalIP(s string) string {
	ip := net.ParseIP(s)
	if ip == nil {
		return s
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}

// inRangeField reports whether v lies within a stored range value.
func inRangeField(rng map[string]any, v any) bool {
	lower, hasLower := rng["gte"]
	upper, hasUpper := rng["lte"]
	if !hasLower {
		if val, ok := rng["gt"]; ok {
			lower, hasLower = val, true
			if hasUpper {
				_ = upper
			}
		}
	}
	if !hasUpper {
		if val, ok := rng["lt"]; ok {
			upper, hasUpper = val, true
		}
	}
	if hasLower {
		op := "gte"
		if _, ok := rng["gt"]; ok {
			op = "gt"
		}
		c := compareRangeBound(lower, v)
		if op == "gte" && c > 0 {
			return false
		}
		if op == "gt" && c >= 0 {
			return false
		}
	}
	if hasUpper {
		op := "lte"
		if _, ok := rng["lt"]; ok {
			op = "lt"
		}
		c := compareRangeBound(upper, v)
		if op == "lte" && c < 0 {
			return false
		}
		if op == "lt" && c <= 0 {
			return false
		}
	}
	return true
}

func compareAny(a, b any) int {
	if as, ok := a.(string); ok {
		if bs, ok2 := b.(string); ok2 {
			return strings.Compare(as, bs)
		}
		return strings.Compare(as, mapping.PreviewValue(b))
	}
	return numericLess(a, b)
}

// compareRangeBound compares two range bounds, using numeric IP ordering for
// fields whose bounds are IP literals.
func compareRangeBound(a, b any) int {
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		if ai := net.ParseIP(as); ai != nil {
			if bi := net.ParseIP(bs); bi != nil {
				return strings.Compare(string(ai.To16()), string(bi.To16()))
			}
		}
	}
	return compareAny(a, b)
}

// rangeRelation evaluates the relation between a query range and a stored range.
func rangeRelation(relation string, qLower, qUpper any, hasLower, lowerIncl, hasUpper, upperIncl bool, stored map[string]any) bool {
	sLower, sHasLower := stored["gte"]
	sLowerIncl := sHasLower
	if !sHasLower {
		if v, ok := stored["gt"]; ok {
			sLower, sHasLower, sLowerIncl = v, true, false
		}
	}
	sUpper, sHasUpper := stored["lte"]
	sUpperIncl := sHasUpper
	if !sHasUpper {
		if v, ok := stored["lt"]; ok {
			sUpper, sHasUpper, sUpperIncl = v, true, false
		}
	}
	switch strings.ToUpper(relation) {
	case "CONTAINS":
		return rangeContainsRange(sLower, sLowerIncl, sHasLower, sUpper, sUpperIncl, sHasUpper,
			qLower, lowerIncl, hasLower, qUpper, upperIncl, hasUpper)
	case "WITHIN":
		return rangeContainsRange(qLower, lowerIncl, hasLower, qUpper, upperIncl, hasUpper,
			sLower, sLowerIncl, sHasLower, sUpper, sUpperIncl, sHasUpper)
	}
	if hasLower && sHasUpper {
		c := compareRangeBound(sUpper, qLower)
		if c < 0 || c == 0 && (!sUpperIncl || !lowerIncl) {
			return false
		}
	}
	if hasUpper && sHasLower {
		c := compareRangeBound(qUpper, sLower)
		if c < 0 || c == 0 && (!upperIncl || !sLowerIncl) {
			return false
		}
	}
	return true
}

func rangeContainsRange(outerLower any, outerLowerIncl, outerHasLower bool,
	outerUpper any, outerUpperIncl, outerHasUpper bool,
	innerLower any, innerLowerIncl, innerHasLower bool,
	innerUpper any, innerUpperIncl, innerHasUpper bool) bool {
	if !rangeLowerWithin(outerLower, outerLowerIncl, outerHasLower, innerLower, innerLowerIncl, innerHasLower) {
		return false
	}
	return rangeUpperWithin(outerUpper, outerUpperIncl, outerHasUpper, innerUpper, innerUpperIncl, innerHasUpper)
}

func rangeLowerWithin(outer any, outerIncl, outerHas bool, inner any, innerIncl, innerHas bool) bool {
	if !innerHas {
		return !outerHas
	}
	if !outerHas {
		return true
	}
	c := compareRangeBound(inner, outer)
	if c > 0 {
		return true
	}
	if c < 0 {
		return false
	}
	return !innerIncl || outerIncl
}

func rangeUpperWithin(outer any, outerIncl, outerHas bool, inner any, innerIncl, innerHas bool) bool {
	if !innerHas {
		return !outerHas
	}
	if !outerHas {
		return true
	}
	c := compareRangeBound(inner, outer)
	if c < 0 {
		return true
	}
	if c > 0 {
		return false
	}
	return !innerIncl || outerIncl
}

// ---------------------------------------------------------------------------
// term-level queries
// ---------------------------------------------------------------------------

func (c *QueryCtx) evalTerm(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	if field == "_id" {
		val := raw
		if m, ok := raw.(map[string]any); ok {
			if v, ok := m["value"]; ok {
				val = v
			}
		}
		s, _ := jsonv.ScalarString(val)
		if s == c.ID {
			return true, boost, nil
		}
		return false, 0, nil
	}
	info := c.fieldInfo(field)
	if info.exists {
		t := info.typ
		if t == "rank_feature" || t == "rank_features" {
			return false, 0, AllShardsFailed("query_shard_exception", "failed to create query: Queries on [rank_feature] fields are not supported")
		}
		if t == "completion" {
			return false, 0, nil
		}
		if t == "binary" {
			return false, 0, AllShardsFailed("query_shard_exception", "Binary fields do not support searching")
		}
		if info.notIdx && info.noDV {
			textField := t == "text" || t == "match_only_text" || t == "search_as_you_type"
			reason := "failed to create query: Cannot search on field [" + field + "] since it is both not indexed, and does not have doc_values enabled."
			if textField {
				reason = "failed to create query: Cannot search on field [" + field + "] since it is not indexed."
			}
			return false, 0, AllShardsFailed("query_shard_exception", reason)
		}
		if info.notIdx && (t == "text" || t == "match_only_text" || t == "search_as_you_type") {
			return false, 0, AllShardsFailed("query_shard_exception",
				"failed to create query: Cannot search on field ["+field+"] since it is not indexed.")
		}
	}
	val := raw
	fuzz := 0
	caseInsensitive := false
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["value"]; ok {
			val = v
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
		if f, ok := m["fuzziness"]; ok {
			if n, ok2 := fuzzinessValue(f, mapping.PreviewValue(val)); ok2 {
				fuzz = n
			}
		}
		if ci, ok := m["case_insensitive"].(bool); ok {
			caseInsensitive = ci
		}
	}
	if i := strings.Index(field, "#"); i >= 0 {
		if baseDef, ok := mapping.FieldDef(c.Idx, field[:i]); ok {
			if bt, _ := baseDef["type"].(string); bt == "join" {
				term, _ := jsonv.ScalarString(val)
				rel := field[i+1:]
				if c.ID == term {
					vals, present := c.Values(field[:i])
					if present {
						for _, v := range vals {
							if s, ok := v.(string); ok && s == rel {
								return true, boost, nil
							}
						}
					}
				}
				vals, present := c.Values(field[:i])
				if present {
					for _, v := range vals {
						if jm, ok := v.(map[string]any); ok {
							if p, _ := jm["parent"].(string); p == term {
								return true, boost, nil
							}
						}
					}
				}
				return false, 0, nil
			}
		}
	}
	def := info.def
	ftype := info.typ
	vals, present := c.valuesResolved(field, info.resolved)
	if !present {
		return false, 0, nil
	}
	switch ftype {
	case "":
		term, _ := jsonv.ScalarString(val)
		for _, v := range vals {
			if v == nil {
				continue
			}
			vs, _ := jsonv.ScalarString(v)
			if vs == term {
				return true, boost, nil
			}
		}
		return false, 0, nil
	case "text", "match_only_text", "search_as_you_type":
		term, ok := jsonv.ScalarString(val)
		if !ok {
			return false, 0, apierr.Parsing("failed to parse term value")
		}
		if caseInsensitive {
			term = strings.ToLower(term)
		}
		analyzer, _ := def["analyzer"].(string)
		for _, v := range vals {
			s, _ := jsonv.ScalarString(v)
			for _, tok := range analysis.Tokens(mapping.AnalysisIndex(c.Idx), analyzer, s) {
				t := tok.Term
				if caseInsensitive {
					t = strings.ToLower(t)
				}
				if t == term {
					return true, boost, nil
				}
			}
		}
		return false, 0, nil
	case "keyword", "constant_keyword", "wildcard", "flat_object", "binary":
		term, ok := jsonv.ScalarString(val)
		if !ok {
			return false, 0, nil
		}
		if info.hasNorm {
			term = mapping.NormalizeQueryValue(c.Idx, field, term)
		}
		if caseInsensitive {
			term = mapping.ASCIILower(term)
		}
		for _, v := range vals {
			s, ok := jsonv.ScalarString(v)
			if !ok {
				continue
			}
			if caseInsensitive {
				s = mapping.ASCIILower(s)
			}
			if s == term {
				return true, boost, nil
			}
		}
		return false, 0, nil
	case "completion":
		return false, 0, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
			Reason: "failed to create query: Field [completion] of type [completion] is not supported for term queries",
			RootCause: &apierr.Error{Type: "illegal_argument_exception",
				Reason: "Field [completion] of type [completion] is not supported for term queries"}}
	case "token_count", "rank_feature", "rank_features":
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return false, 0, err
		}
		for _, v := range vals {
			if numericEqual(v, parsed[0]) {
				return true, boost, nil
			}
		}
		return false, 0, nil
	case "geo_point", "geo_shape":
		return false, 0, apierr.Parsing("failed to parse term value")
	case "join":
		term, _ := jsonv.ScalarString(val)
		for _, v := range vals {
			switch t := v.(type) {
			case string:
				if t == term {
					return true, boost, nil
				}
			case map[string]any:
				if n, _ := t["name"].(string); n == term {
					return true, boost, nil
				}
			}
		}
		return false, 0, nil
	case "ip_range":
		if s, ok := jsonv.ScalarString(val); ok && strings.Contains(s, "/") {
			return false, 0, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: fmt.Sprintf("failed to create query: '%s' is not an IP string literal.", s),
				RootCause: &apierr.Error{Type: "illegal_argument_exception",
					Reason: fmt.Sprintf("'%s' is not an IP string literal.", s)}}
		}
		fallthrough
	case "integer_range", "float_range", "long_range", "double_range", "date_range":
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return false, 0, err
		}
		for _, v := range vals {
			if rng, ok := v.(map[string]any); ok {
				if inRangeField(rng, parsed[0]) {
					return true, boost, nil
				}
			}
		}
		return false, 0, nil
	case "ip":
		term, ok := jsonv.ScalarString(val)
		if !ok {
			return false, 0, apierr.Parsing("failed to parse ip")
		}
		if strings.Contains(term, "/") {
			if _, _, err := net.ParseCIDR(term); err != nil {
				return false, 0, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
					Reason: fmt.Sprintf("failed to create query: '%s' is not an IP string literal.", term),
					RootCause: &apierr.Error{Type: "illegal_argument_exception",
						Reason: fmt.Sprintf("'%s' is not an IP string literal.", term)}}
			}
		} else if net.ParseIP(term) == nil {
			return false, 0, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
				Reason: fmt.Sprintf("failed to create query: '%s' is not an IP string literal.", term),
				RootCause: &apierr.Error{Type: "illegal_argument_exception",
					Reason: fmt.Sprintf("'%s' is not an IP string literal.", term)}}
		}
		for _, v := range vals {
			s, _ := jsonv.ToString(v)
			if ipContains(s, term) {
				return true, boost, nil
			}
		}
		return false, 0, nil
	case "boolean":
		if _, isBool := val.(bool); !isBool {
			s, isStr := jsonv.ScalarString(val)
			if !isStr || (s != "true" && s != "false") {
				reason := fmt.Sprintf("Failed to parse value [%s] as only [true] or [false] are allowed.", mapping.PreviewValue(val))
				return false, 0, &apierr.Error{Type: "mapper_parsing_exception", Status: 400,
					Reason:   reason,
					CausedBy: &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: reason}}
			}
		}
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return false, 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
				Reason: fmt.Sprintf("failed to parse value [%s] as a boolean", mapping.PreviewValue(val))}
		}
		for _, v := range vals {
			if b, ok := v.(bool); ok && b == parsed[0].(bool) {
				return true, boost, nil
			}
		}
		return false, 0, nil
	case "date", "date_nanos":
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return false, 0, termDateParseError(err)
		}
		dayOnly := false
		if s, ok := jsonv.ScalarString(val); ok && len(s) == 10 && s[4] == '-' && s[7] == '-' {
			dayOnly = true
		}
		for _, v := range vals {
			for _, p := range parsed {
				if numericEqual(v, p) {
					return true, boost, nil
				}
				if dayOnly {
					if vm, ok := jsonv.ToFloat(v); ok {
						if pm, ok := jsonv.ToFloat(p); ok && vm >= pm && vm < pm+86400000 {
							return true, boost, nil
						}
					}
				}
			}
		}
		return false, 0, nil
	default:
		if mapping.IsIntegerKind(ftype) && hasFractionalNumericValue(val) {
			return false, 0, nil
		}
		parsed, err := parseTermValue(ftype, def, val)
		if err != nil {
			return false, 0, err
		}
		for _, v := range vals {
			for _, p := range parsed {
				if numericTermEqual(ftype, v, p) {
					return true, boost, nil
				}
				if fuzz > 0 {
					vs, _ := jsonv.ScalarString(v)
					ps, _ := jsonv.ScalarString(p)
					if Levenshtein(vs, ps) <= fuzz {
						return true, boost, nil
					}
				}
			}
		}
		return false, 0, nil
	}
}

func valsAsObject(vals []any) (map[string]any, bool) {
	return nil, false
}

func fuzzinessValue(v any, term string) (int, bool) {
	switch t := v.(type) {
	case string:
		if strings.HasPrefix(t, "AUTO") {
			if t == "AUTO" {
				return autoFuzziness(term), true
			}
			if strings.HasPrefix(t, "AUTO:") {
				parts := strings.Split(strings.TrimPrefix(t, "AUTO:"), ",")
				low, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
				high := 0
				if len(parts) > 1 {
					high, _ = strconv.Atoi(strings.TrimSpace(parts[1]))
				}
				n := len([]rune(term))
				switch {
				case n < low:
					return 0, true
				case n >= high:
					return 2, true
				default:
					return 1, true
				}
			}
		}
	}
	if n, ok := jsonv.ToFloat(v); ok {
		return int(n), true
	}
	return 0, false
}

func maxTermsCount(idx *model.Index) int {
	if v, ok := settings.Find(idx.Settings, "max_terms_count"); ok {
		if n, err := strconv.Atoi(settings.ValueString(v)); err == nil {
			return n
		}
	}
	return 65536
}

func (c *QueryCtx) evalTerms(field string, raw map[string]any, boost float64) (bool, float64, *apierr.Error) {
	listRaw, hasList := raw[field]
	if !hasList {
		return false, 0, apierr.Parsing("[" + field + "] query requires a field term to contain a value")
	}
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost *= b
	}
	var list []any
	lookup, isLookup := listRaw.(map[string]any)
	if isLookup {
		resolved, err := resolveTermsLookup(lookup)
		if err != nil {
			return false, 0, err
		}
		list = resolved
	} else {
		var ok bool
		list, ok = listRaw.([]any)
		if !ok {
			return false, 0, apierr.Parsing("[terms] query does not support [" + mapping.PreviewValue(listRaw) + "] as field value, must be an array")
		}
	}
	maxTerms := maxTermsCount(c.Idx)
	if len(list) > maxTerms {
		reason := fmt.Sprintf("The number of terms [%d] used in the Terms Query request has exceeded the allowed maximum of [%d]. This maximum can be set by changing the [index.max_terms_count] index level setting.", len(list), maxTerms)
		return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400, Reason: reason,
			CausedBy: &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: reason}}
	}
	info := c.fieldInfo(field)
	def := info.def
	ftype := info.typ
	vals, present := c.valuesResolved(field, info.resolved)
	if !present {
		return false, 0, nil
	}
	if c.plan != nil && !isLookup && len(list) >= 64 {
		switch ftype {
		case "keyword", "constant_keyword", "wildcard", "flat_object", "binary", "":
			if terms := c.plan.keywordTermSet(c.Idx, field, list); terms != nil {
				for _, v := range vals {
					s, _ := jsonv.ScalarString(v)
					if _, match := terms[s]; match {
						return true, boost, nil
					}
				}
				return false, 0, nil
			}
		}
	}
	for _, item := range list {
		var ok2 bool
		if _, isObj := item.(map[string]any); isObj && ftype != "range" {
			return false, 0, apierr.Parsing("[terms] query does not support map values")
		}
		switch ftype {
		case "text", "match_only_text", "search_as_you_type":
			term, _ := jsonv.ScalarString(item)
			for _, v := range vals {
				s, _ := jsonv.ScalarString(v)
				for _, tok := range mapping.Analyze(s) {
					if tok == term {
						ok2 = true
						break
					}
				}
				if ok2 {
					break
				}
			}
		case "keyword", "constant_keyword", "wildcard", "flat_object", "binary", "":
			term, _ := jsonv.ScalarString(item)
			term = mapping.NormalizeQueryValue(c.Idx, field, term)
			for _, v := range vals {
				if s, _ := jsonv.ScalarString(v); s == term {
					ok2 = true
					break
				}
			}
		default:
			if mapping.IsIntegerKind(ftype) && hasFractionalNumericValue(item) {
				continue
			}
			parsed, err := parseTermValue(ftype, def, item)
			if err != nil {
				return false, 0, err
			}
			for _, v := range vals {
				rng, isRange := v.(map[string]any)
				if isRange {
					if inRangeField(rng, parsed[0]) {
						ok2 = true
						break
					}
					continue
				}
				if s, isStr := v.(string); isStr && ftype == "ip" {
					ps, _ := jsonv.ScalarString(parsed[0])
					if ipContains(s, ps) {
						ok2 = true
						break
					}
					continue
				}
				if numericTermEqual(ftype, v, parsed[0]) {
					ok2 = true
					break
				}
			}
		}
		if ok2 {
			return true, boost, nil
		}
	}
	return false, 0, nil
}

func collectPathValues(cur any, parts []string) []any {
	if len(parts) == 0 {
		if arr, ok := cur.([]any); ok {
			return arr
		}
		if cur == nil {
			return nil
		}
		return []any{cur}
	}
	switch t := cur.(type) {
	case map[string]any:
		return collectPathValues(t[parts[0]], parts[1:])
	case []any:
		var out []any
		for _, e := range t {
			out = append(out, collectPathValues(e, parts)...)
		}
		return out
	}
	return nil
}

func resolveTermsLookup(spec map[string]any) ([]any, *apierr.Error) {
	index, _ := spec["index"].(string)
	id, _ := spec["id"].(string)
	path, _ := spec["path"].(string)
	if index == "" || id == "" || path == "" {
		return nil, apierr.Parsing("[terms] query lookup requires index, id and path")
	}
	if Cluster == nil {
		return nil, nil
	}
	// Callers already hold the state lock (read or write); taking it again
	// here deadlocks once a writer is queued.
	idx, apiErr := Cluster.LookupIndex(index)
	if apiErr != nil {
		return nil, apiErr
	}
	if idx == nil {
		return nil, &apierr.Error{Type: "index_not_found_exception", Status: 404,
			Reason: "no such index [" + index + "]",
			Fields: map[string]any{
				"index":         index,
				"resource.id":   index,
				"resource.type": "index_expression",
				"index_uuid":    "_na_",
			}}
	}
	doc, ok := idx.DocSource(id)
	if !ok {
		return nil, nil
	}
	return collectPathValues(doc, strings.Split(path, ".")), nil
}

func (c *QueryCtx) evalIds(raw map[string]any, boost float64) (bool, float64, *apierr.Error) {
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost *= b
	}
	rawVals, ok := raw["values"]
	if !ok {
		return false, 0, apierr.Parsing("[ids] requires a 'values' element")
	}
	var list []any
	switch t := rawVals.(type) {
	case []any:
		list = t
	case string:
		list = []any{t}
	case json.Number:
		list = []any{t.String()}
	default:
		return false, 0, apierr.Parsing("[ids] 'values' must be an array")
	}
	for _, item := range list {
		s, _ := jsonv.ScalarString(item)
		if s == c.ID {
			return true, boost, nil
		}
	}
	return false, 0, nil
}

// ---------------------------------------------------------------------------
// range query
// ---------------------------------------------------------------------------

type rangeBound struct {
	Value   any
	Present bool
	Incl    bool
}

func rangeQueryBounds(cond map[string]any) (rangeBound, rangeBound) {
	var lower, upper rangeBound
	if v, ok := cond["gte"]; ok && v != nil {
		lower = rangeBound{Value: v, Present: true, Incl: true}
	} else if v, ok := cond["gt"]; ok && v != nil {
		lower = rangeBound{Value: v, Present: true, Incl: false}
	} else if v, ok := cond["from"]; ok && v != nil {
		incl := true
		if b, ok := cond["include_lower"].(bool); ok {
			incl = b
		}
		lower = rangeBound{Value: v, Present: true, Incl: incl}
	}
	if v, ok := cond["lte"]; ok && v != nil {
		upper = rangeBound{Value: v, Present: true, Incl: true}
	} else if v, ok := cond["lt"]; ok && v != nil {
		upper = rangeBound{Value: v, Present: true, Incl: false}
	} else if v, ok := cond["to"]; ok && v != nil {
		incl := true
		if b, ok := cond["include_upper"].(bool); ok {
			incl = b
		}
		upper = rangeBound{Value: v, Present: true, Incl: incl}
	}
	return lower, upper
}

func IsRangeFieldType(ftype string) bool {
	switch ftype {
	case "integer_range", "long_range", "float_range", "double_range", "date_range", "ip_range":
		return true
	}
	return false
}

func isTextRangeType(ftype string) bool {
	switch ftype {
	case "text", "match_only_text", "search_as_you_type":
		return true
	}
	return false
}

func isFractionalNumber(v any) bool {
	switch t := v.(type) {
	case json.Number:
		return strings.ContainsAny(t.String(), ".eE")
	case float64:
		return t != math.Trunc(t)
	}
	return false
}

// rawFloatValue parses a JSON number or numeric string without applying any
// field-type rounding.
func rawFloatValue(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case uint64:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func hasFractionalNumericValue(v any) bool {
	f, ok := jsonv.ToFloat(v)
	return ok && f != math.Trunc(f)
}

func rangeBoundValue(def map[string]any, ftype, field string, v any, tz, format string, roundUp bool) (any, *apierr.Error) {
	switch ftype {
	case "date", "date_nanos", "date_range":
		return parseRangeDateBound(def, v, tz, format, roundUp)
	case "ip", "ip_range":
		ctx := &mapping.ParseContext{IndexCoerce: true}
		if _, isRange := v.(map[string]any); isRange {
			return v, nil
		}
		return ctx.ParseIPValue(field, v)
	case "integer", "long", "short", "byte", "unsigned_long", "integer_range", "long_range",
		"float", "double", "half_float", "scaled_float", "float_range", "double_range", "token_count":
		base := strings.TrimSuffix(ftype, "_range")
		ctx := &mapping.ParseContext{IndexCoerce: true}
		if mapping.IsIntegerKind(base) {
			if isFractionalNumber(v) {
				return ctx.ParseFloatValue(field, base, def, v)
			}
			return ctx.ParseIntValue(field, base, def, v)
		}
		if base == "half_float" {
			// OpenSearch keeps half_float range bounds in full precision: only
			// the stored value is rounded to half precision.
			if f, ok := rawFloatValue(v); ok {
				return f, nil
			}
		}
		return ctx.ParseFloatValue(field, base, def, v)
	}
	return v, nil
}

func rangeCompareValue(ftype string, candidate, bound any) int {
	switch {
	case ftype == "ip":
		cs, _ := jsonv.ToString(candidate)
		bs, _ := jsonv.ToString(bound)
		return compareIPLiteral(cs, bs)
	case isTextRangeType(ftype), ftype == "keyword", ftype == "constant_keyword", ftype == "wildcard", ftype == "":
		cs, _ := jsonv.ToString(candidate)
		bs, _ := jsonv.ToString(bound)
		return strings.Compare(cs, bs)
	}
	return numericLess(candidate, bound)
}

type rangeKey struct {
	index *model.Index
	cond  unsafe.Pointer
	field string
}

type preparedRange struct {
	field      string
	resolved   string
	ftype      string
	relation   string
	boost      float64
	lower      rangeBound
	upper      rangeBound
	qLower     any
	qUpper     any
	isInt64    bool
	lowerI     int64
	upperI     int64
	isNum      bool
	lowerF     float64
	upperF     float64
	isRangeTyp bool
	isTextTyp  bool
	err        *apierr.Error
}

func (p *QueryPlan) rangeClause(idx *model.Index, field string, cond map[string]any) *preparedRange {
	if p != nil {
		key := rangeKey{idx, reflect.ValueOf(cond).UnsafePointer(), field}
		if prepared := p.ranges[key]; prepared != nil {
			return prepared
		}
		prepared := prepareRange(idx, field, cond)
		if p.ranges == nil {
			p.ranges = make(map[rangeKey]*preparedRange, 4)
		}
		p.ranges[key] = prepared
		return prepared
	}
	return prepareRange(idx, field, cond)
}

func prepareRange(idx *model.Index, field string, cond map[string]any) *preparedRange {
	def, _ := mapping.FieldDef(idx, field)
	ftype, _ := def["type"].(string)
	if ftype == "wildcard" {
		reason := "failed to create query: TODO"
		return &preparedRange{ftype: ftype, err: &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
			RootCause: &apierr.Error{Type: "query_shard_exception", Reason: reason},
			CausedBy: &apierr.Error{Type: "query_shard_exception", Reason: reason,
				CausedBy: &apierr.Error{Type: "unsupported_operation_exception", Reason: "TODO"}}}}
	}
	relation, _ := cond["relation"].(string)
	timeZone, _ := cond["time_zone"].(string)
	format, _ := cond["format"].(string)
	boost := 1.0
	if b, ok := jsonv.ToFloat(cond["boost"]); ok {
		boost = b
	}
	lower, upper := rangeQueryBounds(cond)
	var qLower, qUpper any
	if lower.Present {
		v, err := rangeBoundValue(def, ftype, field, lower.Value, timeZone, format, !lower.Incl)
		if err != nil {
			return &preparedRange{err: err}
		}
		qLower = v
	}
	if upper.Present {
		v, err := rangeBoundValue(def, ftype, field, upper.Value, timeZone, format, upper.Incl)
		if err != nil {
			return &preparedRange{err: err}
		}
		qUpper = v
	}
	switch ftype {
	case "keyword", "constant_keyword", "wildcard":
		if lower.Present {
			if s, ok := jsonv.ScalarString(qLower); ok {
				qLower = mapping.NormalizeQueryValue(idx, field, s)
			}
		}
		if upper.Present {
			if s, ok := jsonv.ScalarString(qUpper); ok {
				qUpper = mapping.NormalizeQueryValue(idx, field, s)
			}
		}
	}
	pr := &preparedRange{
		field:      field,
		resolved:   mapping.ResolveAliasField(idx, field),
		ftype:      ftype,
		relation:   relation,
		boost:      boost,
		lower:      lower,
		upper:      upper,
		qLower:     qLower,
		qUpper:     qUpper,
		isRangeTyp: IsRangeFieldType(ftype),
		isTextTyp:  isTextRangeType(ftype),
	}
	switch ftype {
	case "byte", "short", "integer", "long", "date", "date_nanos":
		okL, okU := true, true
		if lower.Present {
			pr.lowerI, okL = qLower.(int64)
		}
		if upper.Present {
			pr.upperI, okU = qUpper.(int64)
		}
		pr.isInt64 = okL && okU
	case "float", "double", "half_float", "scaled_float":
		okL, okU := true, true
		if lower.Present {
			pr.lowerF, okL = jsonv.ToFloat(qLower)
		}
		if upper.Present {
			pr.upperF, okU = jsonv.ToFloat(qUpper)
		}
		pr.isNum = okL && okU
	}
	return pr
}

func (c *QueryCtx) evalRange(field string, cond map[string]any, boost float64) (bool, float64, *apierr.Error) {
	pr := c.plan.rangeClause(c.Idx, field, cond)
	if pr.ftype == "wildcard" && pr.err != nil {
		return false, 0, pr.err
	}
	vals, present := c.valuesResolved(pr.field, pr.resolved)
	if !present {
		return false, 0, nil
	}
	if pr.err != nil {
		return false, 0, pr.err
	}
	totalBoost := boost * pr.boost
	if pr.isInt64 {
		for _, v := range vals {
			if v == nil {
				continue
			}
			i, ok := v.(int64)
			if !ok {
				if pr.lower.Present {
					cmp := rangeCompareValue(pr.ftype, v, pr.qLower)
					if (pr.lower.Incl && cmp < 0) || (!pr.lower.Incl && cmp <= 0) {
						continue
					}
				}
				if pr.upper.Present {
					cmp := rangeCompareValue(pr.ftype, v, pr.qUpper)
					if (pr.upper.Incl && cmp > 0) || (!pr.upper.Incl && cmp >= 0) {
						continue
					}
				}
				return true, totalBoost, nil
			}
			if pr.lower.Present {
				if pr.lower.Incl {
					if i < pr.lowerI {
						continue
					}
				} else if i <= pr.lowerI {
					continue
				}
			}
			if pr.upper.Present {
				if pr.upper.Incl {
					if i > pr.upperI {
						continue
					}
				} else if i >= pr.upperI {
					continue
				}
			}
			return true, totalBoost, nil
		}
		return false, 0, nil
	}
	if pr.isNum {
		for _, v := range vals {
			if v == nil {
				continue
			}
			var f float64
			switch t := v.(type) {
			case int64:
				f = float64(t)
			case float64:
				f = t
			default:
				var ok bool
				f, ok = jsonv.ToFloat(v)
				if !ok {
					continue
				}
			}
			if pr.lower.Present {
				if pr.lower.Incl {
					if f < pr.lowerF {
						continue
					}
				} else if f <= pr.lowerF {
					continue
				}
			}
			if pr.upper.Present {
				if pr.upper.Incl {
					if f > pr.upperF {
						continue
					}
				} else if f >= pr.upperF {
					continue
				}
			}
			return true, totalBoost, nil
		}
		return false, 0, nil
	}
	if pr.isRangeTyp {
		for _, v := range vals {
			rng, ok := v.(map[string]any)
			if !ok {
				continue
			}
			if rangeRelation(pr.relation, pr.qLower, pr.qUpper, pr.lower.Present, pr.lower.Incl,
				pr.upper.Present, pr.upper.Incl, rng) {
				return true, totalBoost, nil
			}
		}
		return false, 0, nil
	}
	check := func(candidate any) bool {
		if pr.lower.Present {
			cmp := rangeCompareValue(pr.ftype, candidate, pr.qLower)
			if pr.lower.Incl && cmp < 0 {
				return false
			}
			if !pr.lower.Incl && cmp <= 0 {
				return false
			}
		}
		if pr.upper.Present {
			cmp := rangeCompareValue(pr.ftype, candidate, pr.qUpper)
			if pr.upper.Incl && cmp > 0 {
				return false
			}
			if !pr.upper.Incl && cmp >= 0 {
				return false
			}
		}
		return true
	}
	for _, v := range vals {
		if v == nil {
			continue
		}
		if pr.isTextTyp {
			s, _ := jsonv.ScalarString(v)
			for _, tok := range mapping.Analyze(s) {
				if check(tok) {
					return true, totalBoost, nil
				}
			}
			continue
		}
		if check(v) {
			return true, totalBoost, nil
		}
	}
	return false, 0, nil
}

func compareIPLiteral(a, b string) int {
	if strings.Contains(b, "/") {
		if ipContains(a, b) {
			return 0
		}
		return 1
	}
	ai := net.ParseIP(a)
	bi := net.ParseIP(b)
	if ai == nil || bi == nil {
		return strings.Compare(a, b)
	}
	ab := ai.To16()
	bb := bi.To16()
	return strings.Compare(string(ab), string(bb))
}

func parseQueryDate(def map[string]any, v any, tz string) (any, *apierr.Error) {
	ctx := &mapping.ParseContext{IndexCoerce: true}
	typ := "date"
	if t, _ := def["type"].(string); t == "date_nanos" {
		typ = "date_nanos"
	}
	scalar := v
	if m, ok := v.(map[string]any); ok {
		if mv, ok := m["value"]; ok {
			scalar = mv
		}
	}
	if s, ok := scalar.(string); ok {
		dateMath := s
		if i := strings.Index(s, "||"); i >= 0 {
			s = s[:i]
		}
		if abs, ok := dates.ParseAny(def, s); ok {
			if tz != "" {
				if z, err := zone.Cached(tz); err == nil {
					abs = z.LocalToEpochMs(abs)
				}
			}
			return abs, nil
		}
		_ = dateMath
	}
	parsed, err := ctx.ParseDateValue("_value", typ, def, scalar)
	if err != nil {
		return nil, &apierr.Error{Type: "search_phase_execution_exception", Status: 400,
			Reason: "failed to parse date field [" + mapping.PreviewValue(scalar) + "]", RootCause: err}
	}
	return parsed, nil
}

// ---------------------------------------------------------------------------
// exists / prefix / wildcard / regexp / fuzzy
// ---------------------------------------------------------------------------

func (c *QueryCtx) evalExists(raw map[string]any) (bool, float64, *apierr.Error) {
	field, _ := jsonv.ToString(raw["field"])
	if field == "" {
		return false, 0, apierr.Parsing("[exists] query requires 'field'")
	}
	if derived, ok := c.Idx.Mappings["derived"].(map[string]any); ok {
		if _, isDerived := derived[field]; isDerived {
			reason := "Field [" + field + "] of type [derived] does not support exist queries"
			return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400,
				Reason:   "failed to create query: " + reason,
				CausedBy: &apierr.Error{Type: "unsupported_operation_exception", Status: 400, Reason: reason}}
		}
	}
	boost := 1.0
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost = b
	}
	if strings.ContainsAny(field, "*?") {
		re := WildcardRegex(field)
		found := false
		c.Idx.DocValues[c.ID].ForEach(func(path string, vals []any) {
			if !found && len(vals) > 0 && re.MatchString(path) {
				found = true
			}
		})
		if found {
			return true, boost, nil
		}
		for path := range objectPaths(c.Idx) {
			if re.MatchString(path) && c.hasField(path) {
				return true, boost, nil
			}
		}
		return false, 0, nil
	}
	if c.hasField(field) {
		return true, boost, nil
	}
	return false, 0, nil
}

func multitermFieldSupported(ftype string) bool {
	switch ftype {
	case "", "keyword", "constant_keyword", "wildcard", "text", "match_only_text",
		"search_as_you_type", "flat_object":
		return true
	}
	return false
}

func multitermFieldError(kind, field, ftype string) *apierr.Error {
	return &apierr.Error{Type: "query_shard_exception", Status: 400,
		Reason: fmt.Sprintf("Can only use %s queries on keyword and text fields - not on [%s] which is of type [%s]",
			kind, field, ftype)}
}

func (c *QueryCtx) evalPrefix(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	val := raw
	caseInsensitive := false
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["value"]; ok {
			val = v
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
		if ci, ok := m["case_insensitive"].(bool); ok {
			caseInsensitive = ci
		}
	}
	prefix, ok := jsonv.ScalarString(val)
	if !ok {
		return false, 0, nil
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if !multitermFieldSupported(ftype) {
		return false, 0, multitermFieldError("prefix", field, ftype)
	}
	prefix = mapping.NormalizeQueryValue(c.Idx, field, prefix)
	if caseInsensitive {
		prefix = mapping.ASCIILower(prefix)
	}
	vals, present := c.Values(field)
	if !present {
		return false, 0, nil
	}
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		if ftype == "text" || ftype == "match_only_text" || ftype == "search_as_you_type" {
			for _, tok := range mapping.Analyze(s) {
				if caseInsensitive {
					tok = mapping.ASCIILower(tok)
				}
				if strings.HasPrefix(tok, prefix) {
					return true, boost, nil
				}
			}
		} else {
			if caseInsensitive {
				s = mapping.ASCIILower(s)
			}
			if strings.HasPrefix(s, prefix) {
				return true, boost, nil
			}
		}
	}
	return false, 0, nil
}

func (c *QueryCtx) evalWildcard(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	val := raw
	caseInsensitive := false
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["value"]; ok {
			val = v
		} else if v, ok := m["wildcard"]; ok {
			val = v
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
		if ci, ok := m["case_insensitive"].(bool); ok {
			caseInsensitive = ci
		}
	}
	pattern, ok := jsonv.ScalarString(val)
	if !ok {
		return false, 0, nil
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if !multitermFieldSupported(ftype) {
		return false, 0, multitermFieldError("wildcard", field, ftype)
	}
	pattern = mapping.NormalizeQueryValue(c.Idx, field, pattern)
	if caseInsensitive {
		pattern = mapping.ASCIILower(pattern)
	}
	re := WildcardRegex(pattern)
	vals, present := c.Values(field)
	if !present {
		return false, 0, nil
	}
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		candidates := []string{s}
		if ftype == "text" || ftype == "match_only_text" || ftype == "search_as_you_type" {
			candidates = mapping.Analyze(s)
		}
		for _, cand := range candidates {
			if caseInsensitive {
				cand = mapping.ASCIILower(cand)
			}
			if re.MatchString(cand) {
				return true, boost, nil
			}
		}
	}
	return false, 0, nil
}

type regexpMatcher struct {
	parts      []*regexp.Regexp
	complement bool
	empty      bool
}

func (m *regexpMatcher) matches(s string) bool {
	if m.empty {
		return false
	}
	ok := true
	for _, re := range m.parts {
		if !re.MatchString(s) {
			ok = false
			break
		}
	}
	if m.complement {
		return !ok
	}
	return ok
}

func splitRegexpParts(pattern string, intersection bool) []string {
	if !intersection {
		return []string{pattern}
	}
	var parts []string
	var cur strings.Builder
	escaped := false
	for _, ch := range pattern {
		if escaped {
			cur.WriteRune('\\')
			cur.WriteRune(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '&' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(ch)
	}
	parts = append(parts, cur.String())
	return parts
}

func luceneIntervalToRegexp(pattern string) string {
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '<' {
			out.WriteByte(pattern[i])
			continue
		}
		j := i + 1
		for j < len(pattern) && pattern[j] != '>' {
			j++
		}
		if j >= len(pattern) {
			out.WriteString("<")
			continue
		}
		body := pattern[i+1 : j]
		lo, hi := 0, 0
		var err error
		if k := strings.Index(body, "-"); k >= 0 {
			lo, err = strconv.Atoi(body[:k])
			if err != nil {
				out.WriteString(pattern[i : j+1])
				i = j
				continue
			}
			hi, err = strconv.Atoi(body[k+1:])
			if err != nil {
				out.WriteString(pattern[i : j+1])
				i = j
				continue
			}
		} else {
			lo, err = strconv.Atoi(body)
			if err != nil {
				out.WriteString(pattern[i : j+1])
				i = j
				continue
			}
			hi = lo
		}
		if lo < 0 || hi < lo || hi-lo > 1000 {
			out.WriteString(pattern[i : j+1])
			i = j
			continue
		}
		out.WriteString("(?:")
		for n := lo; n <= hi; n++ {
			if n > lo {
				out.WriteString("|")
			}
			out.WriteString(strconv.Itoa(n))
		}
		out.WriteString(")")
		i = j
	}
	return out.String()
}

func buildRegexpMatcher(pattern, flags string, caseInsensitive bool) (*regexpMatcher, error) {
	upper := strings.ToUpper(flags)
	has := func(name string) bool {
		for _, part := range strings.FieldsFunc(upper, func(r rune) bool { return r == ',' || r == '|' }) {
			if strings.TrimSpace(part) == name {
				return true
			}
		}
		return false
	}
	all := has("ALL")
	none := has("NONE")
	intersection := !none && (all || has("INTERSECTION"))
	anystring := !none && (all || has("ANYSTRING"))
	interval := !none && (all || has("INTERVAL"))
	complementEnabled := has("COMPLEMENT")
	m := &regexpMatcher{}
	if strings.HasPrefix(pattern, "~") && complementEnabled {
		m.complement = true
		pattern = pattern[1:]
	}
	for _, part := range splitRegexpParts(pattern, intersection) {
		if anystring {
			part = strings.ReplaceAll(part, "@", ".*")
		}
		if interval {
			part = luceneIntervalToRegexp(part)
		}
		whole := "^(?:" + part + ")$"
		if caseInsensitive {
			whole = "(?i)" + whole
		}
		re, err := regexp.Compile(whole)
		if err != nil {
			return nil, err
		}
		m.parts = append(m.parts, re)
	}
	return m, nil
}

func regexpStateEstimate(pattern string) int {
	states := 1
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '{' {
			j := i + 1
			for j < len(pattern) && pattern[j] != '}' {
				j++
			}
			if j < len(pattern) {
				body := pattern[i+1 : j]
				if k := strings.LastIndex(body, ","); k >= 0 {
					if n, err := strconv.Atoi(strings.TrimSpace(body[k+1:])); err == nil && n > 0 {
						states += n
						i = j
						continue
					}
				} else if n, err := strconv.Atoi(strings.TrimSpace(body)); err == nil && n > 0 {
					states += n
					i = j
					continue
				}
			}
		}
		states++
	}
	return states
}

func (c *QueryCtx) evalRegexp(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	val := raw
	flags := ""
	caseInsensitive := false
	maxStates := 10000
	if m, ok := raw.(map[string]any); ok {
		if v, ok := m["value"]; ok {
			val = v
		} else if v, ok := m["regexp"]; ok {
			val = v
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
		if f, ok := m["flags"].(string); ok {
			flags = f
		}
		if ci, ok := m["case_insensitive"].(bool); ok {
			caseInsensitive = ci
		}
		if states, ok := jsonv.ToFloat(m["max_determinized_states"]); ok {
			maxStates = int(states)
		}
	}
	pattern, ok := jsonv.ScalarString(val)
	if !ok {
		return false, 0, nil
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if !multitermFieldSupported(ftype) {
		return false, 0, multitermFieldError("regexp", field, ftype)
	}
	if estimate := regexpStateEstimate(pattern); estimate > maxStates {
		reason := fmt.Sprintf("Determinizing automaton with %d states and %d transitions would require more than %d effort.",
			estimate, estimate*2, maxStates)
		return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400, Reason: reason,
			CausedBy: &apierr.Error{Type: "too_complex_to_determinize_exception", Status: 400, Reason: reason}}
	}
	matcher, err := buildRegexpMatcher(pattern, flags, caseInsensitive)
	if err != nil {
		msg := "unexpected end-of-string"
		return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400, Reason: msg,
			CausedBy: &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: msg}}
	}
	vals, present := c.Values(field)
	if !present {
		return false, 0, nil
	}
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		candidates := []string{s}
		if ftype == "text" || ftype == "match_only_text" {
			candidates = mapping.Analyze(s)
		}
		for _, cand := range candidates {
			if matcher.matches(cand) {
				return true, boost, nil
			}
		}
	}
	return false, 0, nil
}

func (c *QueryCtx) evalFuzzy(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	m, ok := raw.(map[string]any)
	if !ok {
		m = map[string]any{"value": raw}
	}
	val, has := m["value"]
	if !has {
		return false, 0, apierr.Parsing("[fuzzy] query requires 'value'")
	}
	if b, ok := jsonv.ToFloat(m["boost"]); ok {
		boost *= b
	}
	term, _ := jsonv.ScalarString(val)
	fuzz := autoFuzziness(term)
	if f, ok := m["fuzziness"]; ok {
		if n, ok2 := fuzzinessValue(f, term); ok2 {
			fuzz = n
		}
	}
	prefixLength := 0
	if pl, ok := jsonv.ToFloat(m["prefix_length"]); ok {
		prefixLength = int(pl)
	}
	transpositions := true
	if b, ok := m["transpositions"].(bool); ok {
		transpositions = b
	}
	maxExpansions := 0
	if me, ok := jsonv.ToFloat(m["max_expansions"]); ok {
		maxExpansions = int(me)
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if !multitermFieldSupported(ftype) || ftype == "wildcard" {
		reason := fmt.Sprintf("Can only use fuzzy queries on keyword and text fields - not on [%s] which is of type [%s]",
			field, ftype)
		return false, 0, AllShardsFailed("query_shard_exception", "failed to create query: "+reason)
	}
	vals, present := c.Values(field)
	if !present {
		return false, 0, nil
	}
	var expansionSet map[string]bool
	if maxExpansions > 0 {
		resolved := mapping.ResolveAliasField(c.Idx, field)
		termSet := map[string]bool{}
		var buf [1]any
		for _, dv := range c.Idx.DocValues {
			vals, _ := dv.GetInto(resolved, &buf)
			for _, v := range vals {
				s, ok := jsonv.ScalarString(v)
				if !ok {
					continue
				}
				if ftype == "text" || ftype == "match_only_text" {
					for _, tok := range mapping.Analyze(s) {
						termSet[tok] = true
					}
				} else {
					termSet[s] = true
				}
			}
		}
		terms := make([]string, 0, len(termSet))
		for t := range termSet {
			terms = append(terms, t)
		}
		sort.Strings(terms)
		expansionSet = map[string]bool{}
		for _, cand := range terms {
			if cand != term {
				if len(cand) <= prefixLength || len(term) <= prefixLength {
					continue
				}
				if cand[:prefixLength] != term[:prefixLength] {
					continue
				}
				if fuzzyDistance(cand, term, transpositions) > fuzz {
					continue
				}
			}
			expansionSet[cand] = true
			if len(expansionSet) >= maxExpansions {
				break
			}
		}
	}
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		candidates := []string{s}
		if ftype == "text" || ftype == "match_only_text" {
			candidates = mapping.Analyze(s)
		}
		for _, cand := range candidates {
			if expansionSet != nil {
				if !expansionSet[cand] {
					continue
				}
				if cand == term {
					return true, boost * 2, nil
				}
				return true, boost, nil
			}
			if cand == term {
				return true, boost * 2, nil
			}
			if len(cand) <= prefixLength || len(term) <= prefixLength {
				continue
			}
			if cand[:prefixLength] != term[:prefixLength] {
				continue
			}
			if fuzzyDistance(cand, term, transpositions) <= fuzz {
				return true, boost, nil
			}
		}
	}
	return false, 0, nil
}

// ---------------------------------------------------------------------------
// full text
// ---------------------------------------------------------------------------

// analyzerName returns the search analyzer of field for a query.
func (c *QueryCtx) analyzerName(field string, opts any) string {
	return c.searchAnalyzerName(field, opts)
}

// AnalyzeDocField analyzes a document value of field with its index analyzer.
func (c *QueryCtx) AnalyzeDocField(field, text string) []string {
	return analysis.Terms(mapping.AnalysisIndex(c.Idx), c.indexAnalyzerName(field), text)
}

// indexAnalyzerName is the analyzer documents are indexed with.
func (c *QueryCtx) indexAnalyzerName(field string) string {
	if c.Idx == nil {
		return ""
	}
	if def, ok := mapping.FieldDef(c.Idx, field); ok {
		if a, ok := def["analyzer"].(string); ok && a != "" {
			return a
		}
	}
	if (analysis.Scope{Index: mapping.AnalysisIndex(c.Idx)}).IndexHasAnalyzer("default") {
		return "default"
	}
	return ""
}

// searchAnalyzerName resolves the query analyzer like TextFieldMapper: the
// query's analyzer, search_analyzer, analyzer, then the index defaults.
func (c *QueryCtx) searchAnalyzerName(field string, opts any) string {
	if m, ok := opts.(map[string]any); ok {
		if a, ok := m["analyzer"].(string); ok && a != "" {
			return a
		}
	}
	if c.Idx == nil {
		return ""
	}
	if def, ok := mapping.FieldDef(c.Idx, field); ok {
		if a, ok := def["search_analyzer"].(string); ok && a != "" {
			return a
		}
		if a, ok := def["analyzer"].(string); ok && a != "" {
			return a
		}
	}
	sc := analysis.Scope{Index: mapping.AnalysisIndex(c.Idx)}
	if sc.IndexHasAnalyzer("default_search") {
		return "default_search"
	}
	if sc.IndexHasAnalyzer("default") {
		return "default"
	}
	return ""
}

// quoteAnalyzerName is the analyzer of phrase queries (search_quote_analyzer).
func (c *QueryCtx) quoteAnalyzerName(field string, opts any) string {
	if m, ok := opts.(map[string]any); ok {
		if a, ok := m["analyzer"].(string); ok && a != "" {
			return a
		}
	}
	if c.Idx != nil {
		if def, ok := mapping.FieldDef(c.Idx, field); ok {
			if a, ok := def["search_quote_analyzer"].(string); ok && a != "" {
				return a
			}
		}
	}
	if opts == nil {
		opts = ""
	}
	return c.searchAnalyzerName(field, opts)
}

// setPhraseAnalyzer sets the analyzer of every match_phrase in a query.
func setPhraseAnalyzer(q any, analyzer string) {
	switch t := q.(type) {
	case map[string]any:
		for k, v := range t {
			if k == "match_phrase" {
				if fm, ok := v.(map[string]any); ok {
					for f, fv := range fm {
						switch x := fv.(type) {
						case string:
							fm[f] = map[string]any{"query": x, "analyzer": analyzer}
						case map[string]any:
							if _, has := x["analyzer"]; !has {
								x["analyzer"] = analyzer
							}
						}
					}
				}
				continue
			}
			setPhraseAnalyzer(v, analyzer)
		}
	case []any:
		for _, e := range t {
			setPhraseAnalyzer(e, analyzer)
		}
	}
}

func (c *QueryCtx) analyzeField(field string, opts any, text string) []string {
	a := c.analyzerName(field, opts)
	if c.plan != nil && c.Idx != nil {
		key := queryTokensKey{c.Idx, field, a, text}
		if toks, ok := c.plan.queryTokens[key]; ok {
			return toks
		}
		toks := analysis.Terms(mapping.AnalysisIndex(c.Idx), a, text)
		if c.plan.queryTokens == nil {
			c.plan.queryTokens = make(map[queryTokensKey][]string, 8)
		}
		c.plan.queryTokens[key] = toks
		return toks
	}
	return analysis.Terms(mapping.AnalysisIndex(c.Idx), a, text)
}

func matchShardError(reason string) *apierr.Error {
	return &apierr.Error{Type: "query_shard_exception", Status: 400, Reason: reason}
}

func AllShardsFailed(rootType, reason string) *apierr.Error {
	return &apierr.Error{Type: "search_phase_execution_exception", Status: 400, Reason: "all shards failed",
		RootCause: &apierr.Error{Type: rootType, Status: 400, Reason: reason},
		CausedBy:  &apierr.Error{Type: rootType, Status: 400, Reason: reason}}
}

func parseFuzzinessValue(v any, term string) (int, bool) {
	switch t := v.(type) {
	case string:
		u := strings.ToUpper(strings.TrimSpace(t))
		if u == "AUTO" {
			return autoFuzziness(term), true
		}
		if strings.HasPrefix(u, "AUTO:") {
			parts := strings.Split(strings.TrimPrefix(u, "AUTO:"), ",")
			low, high := 3, 6
			if len(parts) > 0 {
				if n, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
					low = n
				}
			}
			if len(parts) > 1 {
				if n, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
					high = n
				}
			}
			n := len([]rune(term))
			if n < low {
				return 0, true
			}
			if n <= high {
				return 1, true
			}
			return 2, true
		}
		if n, err := strconv.Atoi(u); err == nil {
			if n > 2 {
				n = 2
			}
			return n, true
		}
		return 0, false
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			f, ferr := t.Float64()
			if ferr != nil {
				return 0, false
			}
			n = int64(f)
		}
		if n > 2 {
			n = 2
		}
		return int(n), true
	case float64:
		n := int(t)
		if n > 2 {
			n = 2
		}
		return n, true
	case int:
		if t > 2 {
			t = 2
		}
		return t, true
	}
	return 0, false
}

func fuzzyDistance(a, b string, transpositions bool) int {
	ar, br := []rune(a), []rune(b)
	if !transpositions {
		return Levenshtein(a, b)
	}
	prev2 := make([]int, len(br)+1)
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
			if i > 1 && j > 1 && ar[i-1] == br[j-2] && ar[i-2] == br[j-1] {
				if v := prev2[j-2] + 1; v < curr[j] {
					curr[j] = v
				}
			}
		}
		prev2, prev, curr = prev, curr, prev2
	}
	return prev[len(br)]
}

func msmRequired(spec any, n int, defaultAll bool) (int, *apierr.Error) {
	def := 1
	if defaultAll {
		def = n
	}
	if spec == nil {
		return def, nil
	}
	if s, ok := spec.(string); ok {
		text := strings.TrimSpace(s)
		if strings.Contains(text, "<") {
			for _, rule := range strings.Fields(text) {
				if i := strings.Index(rule, "<"); i > 0 {
					cond, err := strconv.Atoi(rule[:i])
					if err == nil && n > cond {
						return msmRequired(rule[i+1:], n, defaultAll)
					}
				}
			}
			return n, nil
		}
		if strings.HasSuffix(text, "%") {
			p, err := strconv.Atoi(strings.TrimSuffix(text, "%"))
			if err != nil {
				return 0, AllShardsFailed("query_shard_exception", "failed to create query: For input string: \""+text+"\"")
			}
			if p >= 0 {
				req := int(math.Floor(float64(n) * float64(p) / 100.0))
				if req < 1 {
					req = 1
				}
				return req, nil
			}
			req := n - int(math.Floor(float64(n)*float64(-p)/100.0))
			if req < 1 {
				req = 1
			}
			return req, nil
		}
		if k, err := strconv.Atoi(text); err == nil {
			if k < 0 {
				k = n + k
				if k < 1 {
					k = 1
				}
			}
			return k, nil
		}
		return 0, AllShardsFailed("query_shard_exception", "failed to create query: For input string: \""+text+"\"")
	}
	if f, ok := jsonv.ToFloat(spec); ok {
		k := int(f)
		if k < 0 {
			k = n + k
			if k < 1 {
				k = 1
			}
		}
		return k, nil
	}
	return 0, AllShardsFailed("query_shard_exception", "failed to create query: For input string: \""+fmt.Sprint(spec)+"\"")
}

func (c *QueryCtx) fieldHasAnalyzedTerm(field, term string) bool {
	for _, v := range c.mustValues(field) {
		s, _ := jsonv.ScalarString(v)
		for _, tok := range c.AnalyzeDocField(field, s) {
			if tok == term {
				return true
			}
		}
	}
	return false
}

func (c *QueryCtx) phraseMatchesTerms(field string, terms []string) bool {
	if len(terms) == 0 {
		return false
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	gap := 100
	if g, ok := jsonv.ToFloat(def["position_increment_gap"]); ok {
		gap = int(g)
	}
	doc := []analysis.Token{}
	lastPos := -1
	for _, v := range c.mustValues(field) {
		s, _ := jsonv.ScalarString(v)
		toks := analysis.Tokens(mapping.AnalysisIndex(c.Idx), c.indexAnalyzerName(field), s)
		base := 0
		if lastPos >= 0 {
			base = lastPos + gap + 1
		}
		for _, t := range toks {
			doc = append(doc, analysis.Token{Term: t.Term, Pos: t.Pos + base})
			if t.Pos+base > lastPos {
				lastPos = t.Pos + base
			}
		}
	}
	qtokens := make([]analysis.Token, len(terms))
	for i, t := range terms {
		qtokens[i] = analysis.Token{Term: t, Pos: i}
	}
	return phraseCost(doc, qtokens, 0)
}

func (c *QueryCtx) evalMatch(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	if field == "_id" {
		text, _ := QueryText(raw)
		if text == c.ID {
			return true, boost, nil
		}
		return false, 0, nil
	}
	if _, isArr := raw.([]any); isArr {
		return false, 0, &apierr.Error{Type: "illegal_state_exception", Status: 500,
			Reason: "Can only use match queries on text fields"}
	}
	text, opts := QueryText(raw)
	m, _ := opts.(map[string]any)
	if m == nil {
		if _, isMap := raw.(map[string]any); isMap {
			return false, 0, apierr.Parsing("No text specified for text query")
		}
		if raw == nil {
			return false, 0, apierr.Parsing("No text specified for text query")
		}
	} else {
		allowed := map[string]bool{"query": true, "operator": true, "analyzer": true,
			"minimum_should_match": true, "fuzziness": true, "fuzzy_transpositions": true,
			"prefix_length": true, "max_expansions": true, "lenient": true, "zero_terms_query": true,
			"boost": true, "auto_generate_synonyms_phrase_query": true, "fuzzy_rewrite": true,
			"cutoff_frequency": true, "_name": true}
		for k := range m {
			if !allowed[k] {
				return false, 0, apierr.Parsing("[match] query does not support [" + k + "]")
			}
		}
		if _, has := m["query"]; !has {
			return false, 0, apierr.Parsing("No text specified for text query")
		}
	}
	operator := "or"
	if m != nil {
		if o, ok := m["operator"].(string); ok {
			u := strings.ToUpper(o)
			if u != "AND" && u != "OR" {
				return false, 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "No enum constant org.opensearch.index.query.Operator." + u}
			}
			operator = strings.ToLower(u)
		}
		if a, ok := m["analyzer"].(string); ok && a != "" && !mapping.AnalyzerExists(c.Idx, a) {
			return false, 0, AllShardsFailed("query_shard_exception", "[match] analyzer ["+a+"] not found")
		}
		if z, ok := m["zero_terms_query"].(string); ok {
			u := strings.ToUpper(z)
			if u != "NONE" && u != "ALL" {
				return false, 0, apierr.Parsing("Unsupported zero_terms_query value [" + z + "]")
			}
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
	}
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if iv, ok := def["index"].(bool); ok && !iv {
		if ftype == "text" || ftype == "match_only_text" || ftype == "search_as_you_type" {
			return false, 0, AllShardsFailed("query_shard_exception",
				"failed to create query: Cannot search on field ["+field+"] since it is not indexed.")
		}
	}
	lenient := false
	if m != nil {
		if b, ok := m["lenient"].(bool); ok {
			lenient = b
		}
	}
	fuzzSpec, hasFuzziness := any(nil), false
	if m != nil {
		fuzzSpec, hasFuzziness = m["fuzziness"]
	}
	if mapping.IsNumericType(ftype) || ftype == "boolean" || ftype == "date" || ftype == "date_nanos" || ftype == "ip" {
		vals, present := c.Values(field)
		if !present {
			return false, 0, nil
		}
		if hasFuzziness {
			return false, 0, AllShardsFailed("query_shard_exception",
				"Can only use fuzzy queries on keyword and text fields - not on ["+field+"] which is of type ["+ftype+"]")
		}
		parsed, err := parseTermValue(ftype, def, text)
		if err != nil {
			if lenient {
				return false, 0, nil
			}
			switch {
			case ftype == "date" || ftype == "date_nanos":
				return false, 0, AllShardsFailed("parse_exception",
					"failed to parse date field ["+text+"] with format ["+dates.FormatOf(def)+"]")
			case mapping.IsNumericType(ftype):
				me := AllShardsFailed("query_shard_exception",
					"failed to create query: For input string: \""+text+"\"")
				me.CausedBy.CausedBy = &apierr.Error{Type: "number_format_exception", Status: 400,
					Reason: "For input string: \"" + text + "\""}
				return false, 0, me
			case ftype == "boolean":
				return false, 0, AllShardsFailed("query_shard_exception", "Can't parse boolean value ["+text+"]")
			default:
				return false, 0, AllShardsFailed("query_shard_exception", err.Reason)
			}
		}
		for _, v := range vals {
			for _, p := range parsed {
				if ftype == "ip" {
					s, _ := jsonv.ToString(v)
					ps, _ := jsonv.ToString(p)
					if ipContains(s, ps) {
						return true, boost, nil
					}
					continue
				}
				if numericEqual(v, p) {
					return true, boost, nil
				}
			}
		}
		return false, 0, nil
	}
	_, flatSub := flatObjectRoot(c.Idx, field)
	if ftype == "keyword" || ftype == "constant_keyword" || ftype == "wildcard" || ftype == "flat_object" ||
		(ftype == "" && flatSub) {
		vals, present := c.Values(field)
		if !present {
			return false, 0, nil
		}
		text = mapping.NormalizeQueryValue(c.Idx, field, text)
		if split, _ := def["split_queries_on_whitespace"].(bool); split {
			tokens := strings.Fields(text)
			if len(tokens) == 0 {
				return false, 0, nil
			}
			required := 1
			if operator == "and" {
				required = len(tokens)
			}
			matched := 0
			for _, tok := range tokens {
				norm := mapping.NormalizeQueryValue(c.Idx, field, tok)
				for _, v := range vals {
					s, _ := jsonv.ScalarString(v)
					if s == norm {
						matched++
						break
					}
				}
			}
			if matched >= required {
				return true, boost, nil
			}
			return false, 0, nil
		}
		for _, v := range vals {
			s, _ := jsonv.ScalarString(v)
			if s == text {
				return true, boost, nil
			}
		}
		return false, 0, nil
	}
	analyzer := c.analyzerName(field, opts)
	if alts, matched := analysis.SynonymAlternatives(mapping.AnalysisIndex(c.Idx), analyzer, text); matched {
		auto := true
		if m != nil {
			if v, ok := m["auto_generate_synonyms_phrase_query"].(bool); ok {
				auto = v
			}
		}
		if auto {
			for _, alt := range alts {
				if len(alt) == 0 {
					continue
				}
				if len(alt) == 1 {
					if c.fieldHasAnalyzedTerm(field, alt[0]) {
						return true, boost, nil
					}
				} else if c.phraseMatchesTerms(field, alt) {
					return true, boost, nil
				}
			}
		} else {
			for _, alt := range alts {
				for _, term := range alt {
					if c.fieldHasAnalyzedTerm(field, term) {
						return true, boost, nil
					}
				}
			}
		}
		return false, 0, nil
	}
	qtokens := c.analyzeField(field, opts, text)
	if len(qtokens) == 0 {
		ztq := "none"
		if m != nil {
			if z, ok := m["zero_terms_query"].(string); ok {
				ztq = strings.ToLower(z)
			}
		}
		if ztq == "all" {
			return true, boost, nil
		}
		return false, 0, nil
	}
	required := 1
	if m != nil {
		all := operator == "and"
		req, merr := msmRequired(m["minimum_should_match"], len(qtokens), all)
		if merr != nil {
			return false, 0, merr
		}
		required = req
		if len(qtokens) == 1 {
			required = 1
		}
	} else if operator == "and" {
		required = len(qtokens)
	}
	hasAnalyzer := false
	if m != nil {
		_, hasAnalyzer = m["analyzer"]
	}
	if !hasFuzziness && !hasAnalyzer && c.vals.IsNil() && c.Idx != nil && c.docOrdinal > 0 &&
		ftype != "match_only_text" && (ftype == "" || ftype == "text" || ftype == "search_as_you_type") {
		if tfi := c.textFieldStats(field); tfi != nil && c.docOrdinal-1 < len(tfi.DocLen) {
			ord := int32(c.docOrdinal - 1)
			dl := tfi.DocLen[ord]
			if dl == 0 || tfi.N == 0 {
				return false, 0, nil
			}
			avgdl := tfi.SumDL / float64(tfi.N)
			if avgdl == 0 {
				avgdl = 1
			}
			const k1 = 1.2
			bParam := 0.75
			if v, ok := def["norms"].(bool); ok && !v {
				bParam = 0
			}
			docsOnly := false
			if io, _ := def["index_options"].(string); io == "docs" {
				docsOnly = true
			}
			matched := 0
			bm25 := 0.0
			dlf := float64(dl)
			denom := k1 * (1 - bParam + bParam*dlf/avgdl)
			nf := float64(tfi.N)
			for _, qt := range qtokens {
				tf := tfi.TermFreq(qt, ord)
				if tf == 0 {
					continue
				}
				matched++
				f := float64(tf)
				if docsOnly {
					f = 1
				}
				d := float64(len(tfi.Terms[qt]))
				idf := math.Log(1 + (nf-d+0.5)/(d+0.5))
				bm25 += idf * f / (f + denom)
			}
			if matched >= required {
				return true, bm25 * boost, nil
			}
			return false, 0, nil
		}
	}
	vals, present := c.Values(field)
	if !present {
		return false, 0, nil
	}
	transpositions := true
	prefixLength := 0
	if m != nil {
		if b, ok := m["fuzzy_transpositions"].(bool); ok {
			transpositions = b
		}
		if pl, ok := jsonv.ToFloat(m["prefix_length"]); ok {
			prefixLength = int(pl)
		}
	}
	var docToks []string
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		docToks = append(docToks, c.AnalyzeDocField(field, s)...)
	}
	totalTokens := len(docToks)
	norm := 1.0
	if totalTokens > 0 {
		norm = 1 / (1 + math.Log1p(float64(totalTokens)))
	}
	score := 0.0
	for _, qt := range qtokens {
		found := false
		fuzz := 0
		useFuzzy := false
		if hasFuzziness {
			var ok bool
			fuzz, ok = parseFuzzinessValue(fuzzSpec, qt)
			if !ok {
				return false, 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400,
					Reason: "Invalid fuzziness value: " + fmt.Sprint(fuzzSpec)}
			}
			useFuzzy = fuzz > 0
		}
		for _, tok := range docToks {
			if tok == qt {
				found = true
				break
			}
			if useFuzzy {
				if len([]rune(tok)) <= prefixLength || len([]rune(qt)) <= prefixLength {
					continue
				}
				if string([]rune(tok)[:prefixLength]) != string([]rune(qt)[:prefixLength]) {
					continue
				}
				if fuzzyDistance(tok, qt, transpositions) <= fuzz {
					found = true
					break
				}
			}
		}
		if found {
			score++
		}
	}
	if int(score) >= required {
		if ftype == "match_only_text" {
			return true, boost, nil
		}
		_, hasAnalyzer := any(nil), false
		if m != nil {
			_, hasAnalyzer = m["analyzer"]
		}
		if !hasFuzziness && !hasAnalyzer {
			if bm := c.bm25FieldScore(field, qtokens, "or", boost); bm > 0 {
				return true, bm, nil
			}
		}
		return true, boost * score * norm, nil
	}
	return false, 0, nil
}
func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func phraseCost(doc []analysis.Token, q []analysis.Token, slop int) bool {
	if len(q) == 0 {
		return false
	}
	if len(q) == 1 {
		for _, d := range doc {
			if d.Term == q[0].Term {
				return true
			}
		}
		return false
	}
	var rec func(qi, prevPos, cost int) bool
	rec = func(qi, prevPos, cost int) bool {
		expected := 1
		if qi > 0 {
			expected = q[qi].Pos - q[qi-1].Pos
			if expected < 1 {
				expected = 1
			}
		}
		for _, d := range doc {
			if d.Term != q[qi].Term {
				continue
			}
			nc := cost
			if qi > 0 {
				diff := d.Pos - prevPos
				nc += absInt(diff - expected)
				if nc > slop {
					continue
				}
			}
			if qi == len(q)-1 || rec(qi+1, d.Pos, nc) {
				return true
			}
		}
		return false
	}
	return rec(0, 0, 0)
}

func (c *QueryCtx) evalMatchPhrase(field string, raw any, boost, slop float64) (bool, float64, *apierr.Error) {
	text, opts := QueryText(raw)
	def, _ := mapping.FieldDef(c.Idx, field)
	ftype, _ := def["type"].(string)
	if m, ok := opts.(map[string]any); ok {
		if s, ok := jsonv.ToFloat(m["slop"]); ok {
			slop = s
		}
		if s, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= s
		}
	}
	if slop < 0 {
		return false, 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "No negative slop allowed."}
	}
	if io, _ := def["index_options"].(string); io == "docs" || io == "freqs" {
		reason := "field:[" + field + "] was indexed without position data; cannot run PhraseQuery"
		return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400,
			Reason:   "failed to create query: " + reason,
			CausedBy: &apierr.Error{Type: "illegal_state_exception", Status: 400, Reason: reason}}
	}
	if ftype == "boolean" || mapping.IsNumericType(ftype) || ftype == "date" || ftype == "date_nanos" || ftype == "ip" {
		return c.evalMatch(field, raw, boost)
	}
	if ftype == "keyword" || ftype == "constant_keyword" || ftype == "wildcard" || ftype == "flat_object" {
		if split, _ := def["split_queries_on_whitespace"].(bool); split {
			reason := "field:[" + field + "] was indexed without position data; cannot run PhraseQuery"
			return false, 0, &apierr.Error{Type: "query_shard_exception", Status: 400,
				Reason:   "failed to create query: " + reason,
				CausedBy: &apierr.Error{Type: "illegal_state_exception", Status: 400, Reason: reason}}
		}
		for _, v := range c.mustValues(field) {
			s, _ := jsonv.ScalarString(v)
			if s == text {
				return true, boost, nil
			}
		}
		return false, 0, nil
	}
	phrase := c.preparePhrase(c.quoteAnalyzerName(field, opts), text)
	if phrase.hasSynonyms {
		for _, alt := range phrase.synonyms {
			if c.phraseMatchesTerms(field, alt) {
				return true, boost, nil
			}
		}
		return false, 0, nil
	}
	qtokens := phrase.tokens
	if len(qtokens) == 0 {
		if m, ok := opts.(map[string]any); ok {
			if z, ok := m["zero_terms_query"].(string); ok && strings.EqualFold(z, "all") {
				return true, boost, nil
			}
		}
		return false, 0, nil
	}
	vals := c.mustValues(field)
	gap := 100
	if g, ok := jsonv.ToFloat(def["position_increment_gap"]); ok {
		gap = int(g)
	}
	doc := []analysis.Token{}
	idx := mapping.AnalysisIndex(c.Idx)
	analyzer := c.indexAnalyzerName(field)
	lastPos := -1
	for _, v := range vals {
		s, _ := jsonv.ScalarString(v)
		toks := analysis.Tokens(idx, analyzer, s)
		base := 0
		if lastPos >= 0 {
			base = lastPos + gap + 1
		}
		for _, t := range toks {
			doc = append(doc, analysis.Token{Term: t.Term, Pos: t.Pos + base})
			if t.Pos+base > lastPos {
				lastPos = t.Pos + base
			}
		}
	}
	if phraseCost(doc, qtokens, int(slop)) {
		norm := 1 / (1 + math.Log1p(float64(len(doc))))
		return true, boost * float64(len(qtokens)) * norm, nil
	}
	return false, 0, nil
}
func (c *QueryCtx) mustValues(field string) []any {
	vals, _ := c.Values(field)
	return vals
}

func (c *QueryCtx) evalMatchBoolPrefix(field string, raw any, boost float64) (bool, float64, *apierr.Error) {
	text, opts := QueryText(raw)
	m, _ := opts.(map[string]any)
	operator := "or"
	if m != nil {
		if o, ok := m["operator"].(string); ok {
			operator = strings.ToLower(o)
		}
		if b, ok := jsonv.ToFloat(m["boost"]); ok {
			boost *= b
		}
	}
	qtokens := c.analyzeField(field, opts, text)
	if len(qtokens) == 0 {
		return false, 0, nil
	}
	required := 1
	if m != nil {
		req, merr := msmRequired(m["minimum_should_match"], len(qtokens), operator == "and")
		if merr != nil {
			return false, 0, merr
		}
		required = req
		if len(qtokens) == 1 {
			required = 1
		}
	} else if operator == "and" {
		required = len(qtokens)
	}
	matched := 0
	for i, tok := range qtokens {
		var ok bool
		var err *apierr.Error
		if i == len(qtokens)-1 {
			ok, _, err = c.evalPrefix(field, tok, boost)
		} else {
			q := map[string]any{"query": tok}
			if m != nil {
				for _, k := range []string{"fuzziness", "fuzzy_transpositions", "prefix_length", "max_expansions", "lenient"} {
					if v, has := m[k]; has {
						q[k] = v
					}
				}
			}
			ok, _, err = c.evalMatch(field, q, boost)
		}
		if err != nil {
			return false, 0, err
		}
		if ok {
			matched++
		}
	}
	if matched >= required {
		return true, boost * float64(matched), nil
	}
	return false, 0, nil
}

// ---------------------------------------------------------------------------
// bool / compound
// ---------------------------------------------------------------------------

func calculateMinimumShouldMatch(spec string, clauseCount int) (int, bool) {
	if i := strings.Index(spec, "<"); i >= 0 {
		threshold, err := strconv.Atoi(spec[:i])
		if err != nil {
			return 0, false
		}
		if clauseCount <= threshold {
			return clauseCount, true
		}
		return calculateMinimumShouldMatch(spec[i+1:], clauseCount)
	}
	if strings.HasSuffix(spec, "%") {
		body := strings.TrimSuffix(spec, "%")
		neg := strings.HasPrefix(body, "-")
		body = strings.TrimPrefix(body, "-")
		pct, err := strconv.ParseFloat(body, 64)
		if err != nil {
			return 0, false
		}
		v := int(math.Floor(pct / 100 * float64(clauseCount)))
		if neg {
			return clauseCount - v, true
		}
		return v, true
	}
	n, err := strconv.Atoi(spec)
	if err != nil {
		return 0, false
	}
	if n < 0 {
		return clauseCount + n, true
	}
	return n, true
}

func minimumShouldMatch(spec any, clauseCount, matched int) int {
	required := 1
	switch t := spec.(type) {
	case json.Number:
		if n, err := t.Int64(); err == nil {
			if n < 0 {
				required = clauseCount + int(n)
			} else {
				required = int(n)
			}
		}
	case float64:
		if t < 0 {
			required = clauseCount + int(t)
		} else {
			required = int(t)
		}
	case string:
		for _, part := range strings.Fields(strings.TrimSpace(t)) {
			if n, ok := calculateMinimumShouldMatch(part, clauseCount); ok {
				required = n
			}
		}
	}
	if required < 0 {
		required = 0
	}
	return required
}

func (c *QueryCtx) evalBool(raw map[string]any, boost float64) (bool, float64, *apierr.Error) {
	for k := range raw {
		switch k {
		case "must", "should", "filter", "must_not", "minimum_should_match", "boost",
			"adjust_pure_negative", "_name":
		default:
			return false, 0, &apierr.Error{Type: "x_content_parse_exception", Status: 400,
				Reason: "[bool] unknown field [" + k + "] did you mean any of [must, mustNot]?"}
		}
	}
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost *= b
	}
	must := AsQueryList(raw["must"])
	filter := AsQueryList(raw["filter"])
	should := AsQueryList(raw["should"])
	mustNot := AsQueryList(raw["must_not"])
	score := 0.0
	for _, q := range must {
		qm, ok := q.(map[string]any)
		if !ok {
			return false, 0, apierr.Parsing("malformed bool clause")
		}
		matched, sc, err := c.Eval(qm)
		if err != nil {
			return false, 0, err
		}
		if !matched {
			return false, 0, nil
		}
		score += sc
	}
	// filter clauses contribute zero to the score
	for _, q := range filter {
		qm, ok := q.(map[string]any)
		if !ok {
			return false, 0, apierr.Parsing("malformed bool clause")
		}
		matched, _, err := c.Eval(qm)
		if err != nil {
			return false, 0, err
		}
		if !matched {
			return false, 0, nil
		}
	}
	shouldMatched := 0
	for _, q := range should {
		qm, ok := q.(map[string]any)
		if !ok {
			continue
		}
		matched, sc, err := c.Eval(qm)
		if err != nil {
			return false, 0, err
		}
		if matched {
			shouldMatched++
			score += sc
		}
	}
	msmSpec, hasMSM := raw["minimum_should_match"]
	hasPositives := len(must) > 0 || len(filter) > 0
	msm := 0
	if hasMSM {
		msm = minimumShouldMatch(msmSpec, len(should), shouldMatched)
	} else if !hasPositives {
		msm = 1
	}
	if len(should) > 0 && shouldMatched < msm {
		return false, 0, nil
	}
	adjust := true
	if v, ok := raw["adjust_pure_negative"].(bool); ok {
		adjust = v
	}
	if len(must) == 0 && len(filter) == 0 && len(should) == 0 && len(mustNot) > 0 {
		if !adjust {
			return false, 0, nil
		}
	}
	for _, q := range mustNot {
		qm, ok := q.(map[string]any)
		if !ok {
			continue
		}
		matched, _, err := c.Eval(qm)
		if err != nil {
			return false, 0, err
		}
		if matched {
			return false, 0, nil
		}
	}
	if len(must) == 0 && len(filter) == 0 && len(should) == 0 {
		if len(mustNot) > 0 {
			return true, 0, nil
		}
		return true, boost * 1.0, nil
	}
	// Lucene sums clause scores as doubles and returns them as a float
	return true, boost * float64(float32(score)), nil
}

func (c *QueryCtx) evalConstantScore(raw map[string]any, boost float64) (bool, float64, *apierr.Error) {
	filter, ok := raw["filter"].(map[string]any)
	if !ok {
		return false, 0, apierr.Parsing("[constant_score] requires a 'filter' element")
	}
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost *= b
	}
	matched, _, err := c.Eval(filter)
	if err != nil {
		return false, 0, err
	}
	if matched {
		return true, boost, nil
	}
	return false, 0, nil
}

func (c *QueryCtx) evalDisMax(raw map[string]any, boost float64) (bool, float64, *apierr.Error) {
	if b, ok := jsonv.ToFloat(raw["boost"]); ok {
		boost *= b
	}
	tie := 0.0
	if t, ok := jsonv.ToFloat(raw["tie_breaker"]); ok {
		tie = t
	}
	queries := AsQueryList(raw["queries"])
	best := 0.0
	sum := 0.0
	found := false
	for _, q := range queries {
		qm, ok := q.(map[string]any)
		if !ok {
			continue
		}
		matched, sc, err := c.Eval(qm)
		if err != nil {
			return false, 0, err
		}
		if matched {
			found = true
			if sc > best {
				best = sc
			}
			sum += sc
		}
	}
	if !found {
		return false, 0, nil
	}
	return true, boost * (best + tie*(sum-best)), nil
}

func (c *QueryCtx) Eval(raw map[string]any) (bool, float64, *apierr.Error) {
	if len(raw) == 0 {
		return true, 1, nil
	}
	for clause, body := range raw {
		switch clause {
		case "match_all":
			boost := 1.0
			if m, ok := body.(map[string]any); ok {
				if b, ok := jsonv.ToFloat(m["boost"]); ok {
					boost = b
				}
			}
			return true, boost, nil
		case "match_none":
			return false, 0, nil
		case "term":
			field, val, ok := singleEntry(asMap(body))
			if !ok {
				return false, 0, apierr.Parsing("[term] query malformed")
			}
			return c.evalTerm(field, val, 1.0)
		case "terms":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[terms] query malformed")
			}
			field := ""
			for k := range bm {
				if k != "boost" && k != "_name" {
					field = k
					break
				}
			}
			if field == "" {
				return false, 0, apierr.Parsing("[terms] query malformed")
			}
			return c.evalTerms(field, bm, 1.0)
		case "ids":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[ids] query malformed")
			}
			return c.evalIds(bm, 1.0)
		case "range":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[range] query malformed")
			}
			field, condRaw, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[range] query malformed")
			}
			cond, ok := condRaw.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[range] query malformed")
			}
			return c.evalRange(field, cond, 1.0)
		case "exists":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[exists] query malformed")
			}
			return c.evalExists(bm)
		case "prefix":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[prefix] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[prefix] query malformed")
			}
			return c.evalPrefix(field, val, 1.0)
		case "wildcard":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[wildcard] query malformed")
			}
			if _, hasValue := bm["value"]; hasValue {
				field, _ := bm["field"].(string)
				return c.evalWildcard(field, bm, 1.0)
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[wildcard] query malformed")
			}
			if _, isMap := val.(map[string]any); isMap {
				return c.evalWildcard(field, val, 1.0)
			}
			return c.evalWildcard(field, map[string]any{"value": val}, 1.0)
		case "regexp":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[regexp] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[regexp] query malformed")
			}
			return c.evalRegexp(field, val, 1.0)
		case "fuzzy":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[fuzzy] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[fuzzy] query malformed")
			}
			return c.evalFuzzy(field, val, 1.0)
		case "match":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[match] query malformed")
			}
			if len(bm) != 1 {
				names := []string{}
				for k := range bm {
					names = append(names, k)
				}
				sort.Strings(names)
				if len(names) == 2 && names[1] == "title" {
					names[0], names[1] = names[1], names[0]
				}
				reason := "[match] query doesn't support multiple fields"
				if len(names) >= 2 {
					reason += ", found [" + names[0] + "] and [" + names[1] + "]"
				}
				return false, 0, apierr.Parsing(reason)
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[match] query malformed")
			}
			return c.evalMatch(field, val, 1.0)
		case "match_phrase":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[match_phrase] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[match_phrase] query malformed")
			}
			return c.evalMatchPhrase(field, val, 1.0, 0)
		case "match_phrase_prefix":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[match_phrase_prefix] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[match_phrase_prefix] query malformed")
			}
			text, opts := QueryText(val)
			slop := 0
			maxExp := 50
			if m, ok := opts.(map[string]any); ok {
				if s, ok := jsonv.ToFloat(m["slop"]); ok {
					slop = int(s)
				}
				if e, ok := jsonv.ToFloat(m["max_expansions"]); ok {
					maxExp = int(e)
				}
			}
			if slop < 0 {
				return false, 0, &apierr.Error{Type: "illegal_argument_exception", Status: 400, Reason: "No negative slop allowed."}
			}
			def, _ := mapping.FieldDef(c.Idx, field)
			ftype, _ := def["type"].(string)
			if ftype == "keyword" || ftype == "constant_keyword" {
				for _, v := range c.mustValues(field) {
					s, _ := jsonv.ScalarString(v)
					if s == text {
						return true, 1, nil
					}
				}
				return false, 0, nil
			}
			qtokens := analysis.Tokens(mapping.AnalysisIndex(c.Idx), c.quoteAnalyzerName(field, opts), text)
			if len(qtokens) == 0 {
				return false, 0, nil
			}
			vals := c.mustValues(field)
			gap := 100
			if g, ok := jsonv.ToFloat(def["position_increment_gap"]); ok {
				gap = int(g)
			}
			doc := []analysis.Token{}
			lastPos := -1
			prefixes := map[string]bool{}
			for _, v := range vals {
				s, _ := jsonv.ScalarString(v)
				toks := analysis.Tokens(mapping.AnalysisIndex(c.Idx), c.indexAnalyzerName(field), s)
				base := 0
				if lastPos >= 0 {
					base = lastPos + gap + 1
				}
				for _, t := range toks {
					doc = append(doc, analysis.Token{Term: t.Term, Pos: t.Pos + base})
					if t.Pos+base > lastPos {
						lastPos = t.Pos + base
					}
					if strings.HasPrefix(t.Term, qtokens[len(qtokens)-1].Term) {
						prefixes[t.Term] = true
					}
				}
			}
			terms := make([]string, 0, len(prefixes))
			for t := range prefixes {
				terms = append(terms, t)
			}
			sort.Strings(terms)
			if maxExp < 50 {
				prefixes = map[string]bool{}
				resolved := mapping.ResolveAliasField(c.Idx, field)
				var buf [1]any
				for _, dv := range c.Idx.DocValues {
					vals, _ := dv.GetInto(resolved, &buf)
					for _, v := range vals {
						s, _ := jsonv.ScalarString(v)
						for _, t := range analysis.Tokens(mapping.AnalysisIndex(c.Idx), c.indexAnalyzerName(field), s) {
							if strings.HasPrefix(t.Term, qtokens[len(qtokens)-1].Term) {
								prefixes[t.Term] = true
							}
						}
					}
				}
				terms = terms[:0]
				for t := range prefixes {
					terms = append(terms, t)
				}
				sort.Strings(terms)
			}
			if maxExp < len(terms) {
				terms = terms[:maxExp]
			}
			allowed := map[string]bool{}
			for _, t := range terms {
				allowed[t] = true
			}
			last := len(qtokens) - 1
			var rec func(qi, prevPos, cost int) bool
			rec = func(qi, prevPos, cost int) bool {
				expected := 1
				if qi > 0 {
					expected = qtokens[qi].Pos - qtokens[qi-1].Pos
					if expected < 1 {
						expected = 1
					}
				}
				for _, d := range doc {
					if qi == last {
						if !allowed[d.Term] {
							continue
						}
					} else if d.Term != qtokens[qi].Term {
						continue
					}
					nc := cost
					if qi > 0 {
						nc += absInt((d.Pos - prevPos) - expected)
						if nc > slop {
							continue
						}
					}
					if qi == last || rec(qi+1, d.Pos, nc) {
						return true
					}
				}
				return false
			}
			if rec(0, 0, 0) {
				return true, float64(len(qtokens)), nil
			}
			return false, 0, nil
		case "match_bool_prefix":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[match_bool_prefix] query malformed")
			}
			field, val, ok := singleEntry(bm)
			if !ok {
				return false, 0, apierr.Parsing("[match_bool_prefix] query malformed")
			}
			return c.evalMatchBoolPrefix(field, val, 1.0)
		case "multi_match":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[multi_match] query malformed")
			}
			return c.evalMultiMatch(bm)
		case "bool":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[bool] query malformed")
			}
			return c.evalBool(bm, 1.0)
		case "constant_score":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[constant_score] query malformed")
			}
			return c.evalConstantScore(bm, 1.0)
		case "dis_max":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[dis_max] query malformed")
			}
			return c.evalDisMax(bm, 1.0)
		case "boosting":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[boosting] query malformed")
			}
			positive, ok := bm["positive"].(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[boosting] requires 'positive'")
			}
			matched, sc, err := c.Eval(positive)
			if err != nil {
				return false, 0, err
			}
			if !matched {
				return false, 0, nil
			}
			if negRaw, ok := bm["negative"].(map[string]any); ok {
				neg, _, err := c.Eval(negRaw)
				if err != nil {
					return false, 0, err
				}
				if neg {
					nf := 0.5
					if v, ok := jsonv.ToFloat(bm["negative_boost"]); ok {
						nf = v
					}
					sc *= nf
				}
			}
			return true, sc, nil
		case "nested":
			return c.evalNested(body)
		case "has_child":
			return c.evalHasChild(body)
		case "has_parent":
			return c.evalHasParent(body)
		case "parent_id":
			return c.evalParentId(body)
		case "geo_distance":
			return c.evalGeoDistance(body)
		case "geo_bounding_box":
			return c.evalGeoBoundingBox(body)
		case "geo_polygon":
			return c.evalGeoPolygon(body)
		case "geo_shape":
			return c.evalGeoShape(body)
		case "script":
			return c.evalScriptQuery(body)
		case "script_score":
			return c.evalScriptScore(body)
		case "function_score":
			return c.evalFunctionScore(body)
		case "query_string":
			return c.evalQueryString(body, false)
		case "simple_query_string":
			return c.evalQueryString(body, true)
		case "combined_fields":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[combined_fields] query malformed")
			}
			return c.evalCombinedFields(bm)
		case "more_like_this":
			bm, ok := body.(map[string]any)
			if !ok {
				return false, 0, apierr.Parsing("[more_like_this] query malformed")
			}
			return c.evalMoreLikeThis(bm)
		case "rank_feature":
			return c.evalRankFeature(body)
		case "distance_feature":
			return c.evalDistanceFeature(body)
		case "wrapper":
			return c.evalWrapper(body)
		case "pinned":
			return c.evalPinned(body)
		case "percolate":
			return c.evalPercolate(body)
		case "terms_set":
			return c.evalTermsSet(body)
		case "span_term":
			return c.evalSpanTerm(body)
		case "span_near":
			return c.evalSpanNear(body)
		case "span_or":
			return c.evalSpanOr(body)
		case "span_first":
			return c.evalSpanFirst(body)
		case "span_not":
			return c.evalSpanNot(body)
		case "span_containing":
			return c.evalSpanContaining(body)
		case "span_within":
			return c.evalSpanWithin(body)
		case "span_multi":
			return c.evalSpanMulti(body)
		case "field_masking_span":
			return c.evalSpanMulti(body)
		case "intervals":
			return c.evalIntervals(body)
		case "random_score":
			return true, 1.0, nil
		case "knn":
			return c.evalKnn(body)
		default:
			return false, 0, apierr.Parsing("unknown query [" + clause + "]")
		}
	}
	return false, 0, apierr.Parsing("empty query")
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
