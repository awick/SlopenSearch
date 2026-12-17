package aggs

import (
	"sort"
	"strings"

	"slopensearch/internal/apierr"
	"slopensearch/internal/jsonv"
	"slopensearch/internal/mapping"
	"slopensearch/internal/model"
)

// canDirectIntTerms reports whether aggs is a single plain `terms` aggregation
// on a single-valued integer field backed by NumericSortColumn (e.g.
// `numeric-term-cardinality-agg-high`: terms on `geonameid` with size 50000).
func canDirectIntTerms(aggs map[string]any, idx *model.Index) bool {
	if len(aggs) != 1 || idx == nil {
		return false
	}
	if derived, _ := idx.Mappings["derived"].(map[string]any); len(derived) != 0 {
		return false
	}
	for name, raw := range aggs {
		if strings.ContainsAny(name, "[]>") {
			return false
		}
		def, ok := raw.(map[string]any)
		if !ok || len(def) != 1 || len(subAggsOf(def)) > 0 || aggTypeOf(def) != "terms" {
			return false
		}
		spec, ok := def["terms"].(map[string]any)
		if !ok {
			return false
		}
		for k := range spec {
			switch k {
			case "field", "size", "min_doc_count", "shard_size", "shard_min_doc_count", "show_term_doc_count_error":
			default:
				return false
			}
		}
		field, _ := jsonv.ToString(spec["field"])
		if field == "" || strings.Contains(field, ".") || strings.HasPrefix(field, "_") {
			return false
		}
		ft := idx.FieldTypes[field]
		if !mapping.IsIntegerKind(ft) || ft == "unsigned_long" {
			return false
		}
		size := jsonv.Int(spec, "size", 10)
		if size <= 0 {
			return false
		}
		minDC := jsonv.Int(spec, "min_doc_count", 1)
		if minDC < 1 {
			return false
		}
		col := idx.SortNumericColumn(field, false)
		if !col.AllSingle() {
			return false
		}
	}
	return true
}

func evalDirectIntTermsAllDocs(aggs map[string]any, idx *model.Index, typed bool) (map[string]any, *apierr.Error) {
	var name string
	var spec map[string]any
	for n, raw := range aggs {
		name = n
		spec = raw.(map[string]any)["terms"].(map[string]any)
	}
	field, _ := jsonv.ToString(spec["field"])
	size := jsonv.Int(spec, "size", 10)
	minDC := jsonv.Int(spec, "min_doc_count", 1)
	showErr, _ := spec["show_term_doc_count_error"].(bool)
	col := idx.SortNumericColumn(field, false)
	n := len(idx.Order)

	counts := make(map[int64]int, min(n, 65536))
	for pos := 0; pos < n; pos++ {
		bits, present, ok := col.RawBits(pos)
		if ok && present {
			counts[int64(bits)]++
		}
	}

	type kv struct {
		key   int64
		count int
	}
	items := make([]kv, 0, len(counts))
	for k, c := range counts {
		if c >= minDC {
			items = append(items, kv{key: k, count: c})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].count != items[j].count {
			return items[i].count > items[j].count
		}
		return items[i].key < items[j].key
	})

	sumOther := 0
	if len(items) > size {
		for _, it := range items[size:] {
			sumOther += it.count
		}
		items = items[:size]
	}

	buckets := make([]any, len(items))
	for i, it := range items {
		if showErr {
			buckets[i] = map[string]any{"key": it.key, "doc_count": it.count, "doc_count_error_upper_bound": 0}
		} else {
			buckets[i] = map[string]any{"key": it.key, "doc_count": it.count}
		}
	}
	outKey := name
	if typed {
		outKey = "lterms#" + name
	}
	return map[string]any{
		outKey: map[string]any{
			"doc_count_error_upper_bound": 0,
			"sum_other_doc_count":         sumOther,
			"buckets":                     buckets,
		},
	}, nil
}
