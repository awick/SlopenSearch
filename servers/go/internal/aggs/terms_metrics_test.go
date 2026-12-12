package aggs

import (
	"reflect"
	"testing"

	"slopensearch/internal/model"
)

func TestTermsMetricsMatchGeneralAggregation(t *testing.T) {
	idx := &model.Index{
		Mappings: map[string]any{"properties": map[string]any{
			"region": map[string]any{"type": "text", "fielddata": true, "fields": map[string]any{
				"raw": map[string]any{"type": "keyword", "ignore_above": 3},
			}},
			"total": map[string]any{"type": "double"},
		}},
		FieldTypes: map[string]string{"region": "text", "region.raw": "keyword", "total": "double"},
		DocValues: map[string]map[string][]any{
			"1": {"region": {"AT AT DE"}, "region.raw": {"AT AT DE"}, "total": {1e16}},
			"2": {"region": {"AT"}, "total": {1.0, 1.0}},
			"3": {"region": {"AT"}, "total": {-1e16}},
			"4": {"region": {"LONG"}, "total": {}},
			"5": {"region": {""}, "total": {5.0}},
		},
	}
	hits := []Hit{
		{Idx: idx, ID: "1", Doc: map[string]any{}},
		{Idx: idx, ID: "2", Doc: map[string]any{}},
		{Idx: idx, ID: "3", Doc: map[string]any{}},
		{Idx: idx, ID: "4", Doc: map[string]any{"total": 99}},
		{Idx: idx, ID: "5", Doc: map[string]any{"region": "ignored"}},
		{Idx: idx, ID: "6", Doc: map[string]any{"region": map[string]any{"raw": "at"}, "total": []any{nil, 3.0}}},
	}
	terms := map[string]any{"field": "region.raw", "missing": "other", "order": map[string]any{"mean": "desc"}}
	sum := map[string]any{"field": "total", "missing": 7, "format": "0.00"}
	numeric := map[string]any{"field": "total"}
	def := map[string]any{"terms": terms, "aggs": map[string]any{
		"population": map[string]any{"sum": sum}, "sum_present": map[string]any{"sum": numeric},
		"mean": map[string]any{"avg": numeric}, "low": map[string]any{"min": sum}, "high": map[string]any{"max": numeric},
	}}
	agg := map[string]any{"by_region": def}
	for _, typed := range []bool{false, true} {
		if prepareTermsMetrics(agg, hits, idx, "", typed) == nil {
			t.Fatal("expected terms with numeric metrics to use direct collection")
		}
		got, err := Evaluate(agg, hits, idx, "", typed)
		if err != nil {
			t.Fatal(err)
		}
		want, err := evalOneAgg("by_region", def, aggDocs(hits, idx, ""), idx, "", typed)
		key := "by_region"
		if typed {
			key = "sterms#" + key
		}
		if err != nil || !reflect.DeepEqual(got[key], want) {
			t.Fatalf("typed %t: got %v, want %v, %v", typed, got[key], want, err)
		}
	}
}
