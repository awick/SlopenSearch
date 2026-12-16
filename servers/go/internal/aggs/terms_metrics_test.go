package aggs

import (
	"reflect"
	"strconv"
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
		DocValues: map[string]model.DocFieldValues{
			"1": model.DocFieldValuesFromMap(map[string][]any{"region": {"AT AT DE"}, "region.raw": {"AT AT DE"}, "total": {1e16}}),
			"2": model.DocFieldValuesFromMap(map[string][]any{"region": {"AT"}, "total": {1.0, 1.0}}),
			"3": model.DocFieldValuesFromMap(map[string][]any{"region": {"AT"}, "total": {-1e16}}),
			"4": model.DocFieldValuesFromMap(map[string][]any{"region": {"LONG"}, "total": {}}),
			"5": model.DocFieldValuesFromMap(map[string][]any{"region": {""}, "total": {5.0}}),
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

func TestTermsMetricsWithOrdinalBuckets(t *testing.T) {
	idx := model.NewIndex("regions")
	idx.Mappings["properties"] = map[string]any{
		"region": map[string]any{"type": "keyword", "ignore_above": 3},
		"value":  map[string]any{"type": "long"},
	}
	idx.FieldTypes["region"], idx.FieldTypes["value"] = "keyword", "long"
	idx.DocValues = make(map[string]model.DocFieldValues)
	hits := make([]Hit, 600)
	for i := range hits {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		doc := map[string]any{}
		idx.Docs[id] = doc
		values := map[string][]any{"value": {int64(i % 10)}}
		switch i % 4 {
		case 0:
			values["region"] = []any{"AT"}
		case 1:
			values["region"] = []any{"AT", "DE"}
			values["value"] = []any{int64(i % 10), int64(i % 7)}
		case 2:
			values["region"] = []any{"LONG"}
		default:
			delete(values, "value")
		}
		idx.DocValues[id] = model.DocFieldValuesFromMap(values)
		hits[i] = Hit{Idx: idx, ID: id, Doc: doc, Ordinal: i + 1}
	}
	agg := map[string]any{"country": map[string]any{
		"terms": map[string]any{"field": "region", "missing": "AT", "order": map[string]any{"total": "desc"}},
		"aggs": map[string]any{
			"total": map[string]any{"sum": map[string]any{"field": "value"}},
			"mean":  map[string]any{"avg": map[string]any{"field": "value", "missing": 5}},
		},
	}}
	plan := prepareTermsMetrics(agg, hits, idx, "", false)
	if plan == nil || plan.ordinalTerms(idx, 3, true) == nil {
		t.Fatal("expected keyword ordinals")
	}
	got, err := Evaluate(agg, hits, idx, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range hits {
		hits[i].Ordinal = 0
	}
	want, err := Evaluate(agg, hits, idx, "", false)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ordinal buckets = %v, want %v, %v", got, want, err)
	}
}

func TestPlainTermsOrdinalBucketsAndFilters(t *testing.T) {
	idx := model.NewIndex("regions")
	idx.Mappings["properties"] = map[string]any{
		"region": map[string]any{"type": "keyword", "ignore_above": 3},
	}
	idx.FieldTypes["region"] = "keyword"
	idx.DocValues = make(map[string]model.DocFieldValues)
	hits := make([]Hit, 600)
	for i := range hits {
		id := strconv.Itoa(i)
		idx.Order = append(idx.Order, id)
		doc := map[string]any{}
		idx.Docs[id] = doc
		values := map[string][]any{}
		switch i % 4 {
		case 0:
			values["region"] = []any{"AT"}
		case 1:
			values["region"] = []any{"AT", "DE"}
		case 2:
			values["region"] = []any{"US"}
		}
		idx.DocValues[id] = model.DocFieldValuesFromMap(values)
		hits[i] = Hit{Idx: idx, ID: id, Doc: doc, Ordinal: i + 1}
	}
	cases := []map[string]any{
		{"country": map[string]any{"terms": map[string]any{"field": "region", "missing": "NONE"}}},
		{"country": map[string]any{"terms": map[string]any{"field": "region", "include": []any{"AT", "DE"}, "missing": "NONE"}}},
		{"country": map[string]any{"terms": map[string]any{"field": "region", "exclude": "US", "missing": "NONE"}}},
	}
	for _, agg := range cases {
		if prepareTermsMetrics(agg, hits, idx, "", false) == nil {
			t.Fatalf("expected plain terms agg to use direct ordinal plan: %v", agg)
		}
		got, err := Evaluate(agg, hits, idx, "", false)
		if err != nil {
			t.Fatal(err)
		}
		noOrd := make([]Hit, len(hits))
		copy(noOrd, hits)
		for i := range noOrd {
			noOrd[i].Ordinal = 0
		}
		want, err := Evaluate(agg, noOrd, idx, "", false)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("agg %v: got %v, want %v, err=%v", agg, got, want, err)
		}
	}
}
